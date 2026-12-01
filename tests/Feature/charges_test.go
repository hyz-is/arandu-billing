package feature_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arandu-io/framework/data"
	"github.com/arandu-io/framework/foundation"
	"github.com/arandu-io/framework/security"
	"github.com/arandu-io/framework/validation"
	"github.com/arandu-io/hesape/database/migrations"

	billing "github.com/hyz-is/arandu-billing"
)

// operatorOf is the operator an application derives from a Grant of its own
// policy, inside one account: the only subject let to charge.
func operatorOf(t *testing.T, tenant string) security.Subject {
	t.Helper()
	op, err := billing.OperatorFor(security.SystemGrant("app.lists.pay", tenant))
	if err != nil {
		t.Fatalf("deriving the operator of %s: %v", tenant, err)
	}
	return op
}

// charge asks for a one-off charge of acme's and answers it, failing the test
// on a refusal.
func (w *world) charge(t *testing.T, tenant, key string, amount int64) *billing.ChargeResult {
	t.Helper()
	r, err := w.svc.CreateCharge(context.Background(), operatorOf(t, tenant), billing.ChargeRequest{
		Amount: amount, Reference: "list:42", Description: "Lista de 120 empresas", Key: key,
		Customer: billing.Customer{Name: "Ana", Email: "ana@example.com"}, ReturnURL: "https://app.example/painel/listas/42",
		ExpiresIn: 24 * time.Hour, Meta: billing.Meta{"list": "42"},
	})
	if err != nil {
		t.Fatalf("charging: %v", err)
	}
	return r
}

// notifyCharge posts the gateway's notification about a one-off charge.
func (w *world) notifyCharge(t *testing.T, chargeID string) int {
	t.Helper()
	return w.serve(w.gateway.OneOffNotification(w.address(), chargeID)).Code
}

// chargeStatus reads what the table says about a charge.
func (w *world) chargeStatus(t *testing.T, id string) string {
	t.Helper()
	var status string
	query := "SELECT status FROM billing_charges WHERE id = ?"
	if w.db.Dialect() == data.DialectPostgres {
		query = numbered(query)
	}
	if err := w.sql.QueryRow(query, id).Scan(&status); err != nil {
		t.Fatalf("reading the charge %s: %v", id, err)
	}
	return status
}

func TestAChargeAsksTheGatewayOnceWhateverTheNumberOfRequests(t *testing.T) {
	t.Parallel()
	w := install(t)

	first := w.charge(t, acme, "list:42:5000", 5000)
	if first.URL == "" || first.Charge.Status != billing.ChargeOpen || first.Charge.Amount != 5000 || first.Charge.TenantID != acme {
		t.Fatalf("the first request answered %+v %q", first.Charge, first.URL)
	}
	again := w.charge(t, acme, "list:42:5000", 5000)
	if again.Charge.ID != first.Charge.ID || again.URL != first.URL {
		t.Fatalf("the same key answered another charge: %s and %s", again.Charge.ID, first.Charge.ID)
	}
	checkouts := w.gateway.ChargeCheckouts()
	if len(checkouts) != 1 {
		t.Fatalf("the gateway was asked for %d checkouts", len(checkouts))
	}
	got := checkouts[0]
	if got.ChargeID != first.Charge.ID || got.Amount != 5000 || got.Tenant != acme || got.Reference != "list:42" ||
		got.IdempotencyKey != "list:42:5000" || got.ExpiresIn != 24*time.Hour || got.Meta["list"] != "42" || got.Customer.Email != "ana@example.com" {
		t.Errorf("the gateway was asked for %+v", got)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM billing_charges"); n != 1 {
		t.Errorf("%d charges were written", n)
	}

	// The key says two requests are one purchase, so it never names another.
	_, err := w.svc.CreateCharge(context.Background(), operatorOf(t, acme), billing.ChargeRequest{
		Amount: 6000, Reference: "list:42", Description: "Lista", Key: "list:42:5000",
	})
	var refused validation.Errors
	if !errors.As(err, &refused) || len(refused["key"]) == 0 {
		t.Fatalf("a key reused for another amount was %v", err)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM billing_charges"); n != 1 {
		t.Errorf("a refused request wrote a charge: %d", n)
	}

	// Another account's charge with the same key is its own.
	other := w.charge(t, globex, "list:42:5000", 5000)
	if other.Charge.ID == first.Charge.ID || other.Charge.TenantID != globex {
		t.Errorf("the key of one account answered the charge of another: %+v", other.Charge)
	}
}

func TestOnlyTheApplicationsOperatorCharges(t *testing.T) {
	t.Parallel()
	w := install(t)
	ctx := context.Background()
	in := billing.ChargeRequest{Amount: 100, Reference: "r", Description: "d", Key: "k"}

	for name, who := range map[string]security.Subject{
		"a member":  member(acme),
		"a manager": owner(acme),
		"the admin": admin(),
		"a guest":   {},
		// The role alone is not the operator: OperatorFor writes the ID prefix too.
		"a hand-built role": {ID: "x", Tenant: acme, Roles: []string{billing.OperatorRole}, Verified: true},
	} {
		if _, err := w.svc.CreateCharge(ctx, who, in); err == nil {
			t.Errorf("%s charged", name)
		}
	}
	if n := w.count(t, "SELECT COUNT(*) FROM billing_charges"); n != 0 {
		t.Fatalf("%d charges were written by who may not", n)
	}
	// The operator reads its own account's charge and no other's.
	made := w.charge(t, acme, "k1", 100)
	if _, err := w.svc.Charge(ctx, operatorOf(t, acme), made.Charge.ID); err != nil {
		t.Errorf("the operator read its own charge: %v", err)
	}
	if _, err := w.svc.Charge(ctx, operatorOf(t, globex), made.Charge.ID); !errors.Is(err, billing.ErrNotFound) {
		t.Errorf("another account's operator read it: %v", err)
	}
	if _, err := w.svc.Charge(ctx, member(acme), made.Charge.ID); err == nil {
		t.Error("a member read a charge")
	}
	if _, err := billing.OperatorFor(security.Grant{}); err == nil {
		t.Error("an operator was derived from the zero Grant")
	}
}

func TestAChargeIsConfirmedOnlyAfterTheGatewayIsAskedAndOnce(t *testing.T) {
	t.Parallel()
	w := install(t)
	made := w.charge(t, acme, "k1", 5000)

	// The gateway posts before the payment is real: the answer is the gateway's.
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK {
		t.Fatalf("a notification about an unpaid charge answered %d", code)
	}
	if got := w.chargeStatus(t, made.Charge.ID); got != "open" {
		t.Fatalf("a notification alone confirmed the charge: %s", got)
	}
	if w.events.count(billing.EventChargePaid) != 0 {
		t.Fatal("the Listener was told of a payment that was never confirmed")
	}
	asked := w.gateway.ChargeQueries()
	if asked == 0 {
		t.Fatal("the notification was believed without asking the gateway again")
	}

	w.gateway.PayOneOff(made.Charge.ID, 5000)
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = w.notifyCharge(t, made.Charge.ID)
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("notification %d answered %d", i, code)
		}
	}
	if got := w.chargeStatus(t, made.Charge.ID); got != "paid" {
		t.Fatalf("the charge is %s", got)
	}
	if n := w.events.count(billing.EventChargePaid); n != 1 {
		t.Fatalf("the Listener was told %d times", n)
	}
	e := w.events.list[len(w.events.list)-1]
	if e.Charge == nil || e.Charge.ID != made.Charge.ID || e.Charge.Reference != "list:42" || e.Charge.Amount != 5000 ||
		e.Charge.Meta["list"] != "42" || e.Tenant != acme || e.Invoice != nil || e.Charge.ProviderRef != "order-"+made.Charge.ID || e.Charge.Method != "pix" {
		t.Errorf("the event is %+v %+v", e, e.Charge)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM activity_log WHERE event = ?", "charge.paid"); n != 1 {
		t.Errorf("%d activity entries record the payment", n)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM activity_log WHERE event = ?", "charge.created"); n != 1 {
		t.Errorf("%d activity entries record the creation", n)
	}
	// The entry names the person the application's Grant was issued to, not the
	// operator derived from it.
	if n := w.count(t, "SELECT COUNT(*) FROM activity_log WHERE event = ? AND causer_id = ?", "charge.created", operatorOf(t, acme).ID[len("operator:"):]); n != 1 {
		t.Errorf("%d activity entries name the person who charged", n)
	}
	// The customer's return asks the gateway too, and finds it paid already.
	got, err := w.svc.RefreshCharge(context.Background(), operatorOf(t, acme), made.Charge.ID)
	if err != nil || got.Status != billing.ChargePaid || w.events.count(billing.EventChargePaid) != 1 {
		t.Errorf("refreshing a paid charge answered %+v, %v", got, err)
	}
}

func TestAPaymentOfAnotherAmountConfirmsNothing(t *testing.T) {
	t.Parallel()
	w := install(t)
	made := w.charge(t, acme, "k1", 5000)

	// A discount of the gateway's own, or a short payment: the gateway received
	// less than the charge asked for.
	w.gateway.PayOneOff(made.Charge.ID, 4500)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusConflict {
		t.Fatalf("a payment of another amount answered %d", code)
	}
	if got := w.chargeStatus(t, made.Charge.ID); got != "open" {
		t.Errorf("the charge is %s", got)
	}
	if w.events.count(billing.EventChargePaid) != 0 {
		t.Error("the Listener was told of a payment that did not match")
	}
	if _, err := w.svc.RefreshCharge(context.Background(), operatorOf(t, acme), made.Charge.ID); !errors.Is(err, billing.ErrAmountMismatch) {
		t.Errorf("refreshing answered %v", err)
	}
	// The right amount then confirms it.
	w.gateway.PayOneOff(made.Charge.ID, 5000)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK || w.chargeStatus(t, made.Charge.ID) != "paid" {
		t.Errorf("the right amount answered %d", code)
	}
}

func TestANotificationNamesARealChargeOrAnswersNothing(t *testing.T) {
	t.Parallel()
	w := install(t)
	w.charge(t, acme, "k1", 5000)

	if code := w.notifyCharge(t, "no-such-charge"); code != http.StatusNotFound {
		t.Errorf("an unknown charge answered %d", code)
	}
	address := w.address()
	if rec := w.serve(w.gateway.Notification(address, "")); rec.Code != http.StatusBadRequest {
		t.Errorf("a notification naming nothing answered %d", rec.Code)
	}
	if rec := w.serve(w.gateway.Notification("/api/billing/notifications/nobody", "x")); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown provider answered %d", rec.Code)
	}
	if w.events.count(billing.EventChargePaid) != 0 || w.count(t, "SELECT COUNT(*) FROM billing_charges WHERE status = ?", "open") != 1 {
		t.Error("a notification that named no charge changed one")
	}
}

func TestAnAuthenticEventNobodyActsOnIsAnsweredAsHandled(t *testing.T) {
	t.Parallel()
	w := install(t)
	made := w.charge(t, acme, "k1", 5000)
	w.gateway.PayOneOff(made.Charge.ID, 5000)

	rec := w.serve(w.gateway.IgnoredNotification(w.address()))
	if rec.Code != http.StatusOK {
		t.Fatalf("an event nobody acts on answered %d", rec.Code)
	}
	if got := w.chargeStatus(t, made.Charge.ID); got != "open" || len(w.events.names()) != 0 {
		t.Errorf("an ignored event changed something: %s %v", got, w.events.names())
	}
}

func TestAPaidChargeIsRefundedOnceAndNeverAgainPaid(t *testing.T) {
	t.Parallel()
	w := install(t)
	made := w.charge(t, acme, "k1", 5000)

	w.gateway.PayOneOff(made.Charge.ID, 5000)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK {
		t.Fatalf("paying answered %d", code)
	}
	w.gateway.RefundOneOff(made.Charge.ID, 5000)
	for i := 0; i < 3; i++ {
		if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK {
			t.Fatalf("refund notification %d answered %d", i, code)
		}
	}
	if got := w.chargeStatus(t, made.Charge.ID); got != "refunded" {
		t.Fatalf("the charge is %s", got)
	}
	if w.events.count(billing.EventChargePaid) != 1 || w.events.count(billing.EventChargeRefunded) != 1 {
		t.Fatalf("the events were %v", w.events.names())
	}
	if names := w.events.names(); names[len(names)-1] != "charge.refunded@"+acme {
		t.Errorf("the refund did not come last: %v", names)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM activity_log WHERE event = ?", "charge.refunded"); n != 1 {
		t.Errorf("%d activity entries record the refund", n)
	}
	// A refunded charge is final: the gateway saying paid again changes nothing.
	w.gateway.PayOneOff(made.Charge.ID, 5000)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK || w.chargeStatus(t, made.Charge.ID) != "refunded" {
		t.Errorf("a refunded charge moved: %d %s", code, w.chargeStatus(t, made.Charge.ID))
	}
	if w.events.count(billing.EventChargePaid) != 1 {
		t.Error("a refunded charge was paid again")
	}
}

func TestARefundTheGatewayReportsBeforeThePaymentConfirmsBoth(t *testing.T) {
	t.Parallel()
	w := install(t)
	made := w.charge(t, acme, "k1", 5000)

	// The paid notification was lost: the first thing this package hears is that
	// the order was refunded. It was paid, and then given back.
	w.gateway.RefundOneOff(made.Charge.ID, 5000)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK {
		t.Fatalf("answered %d", code)
	}
	if got := w.events.names(); len(got) != 2 || got[0] != "charge.paid@"+acme || got[1] != "charge.refunded@"+acme {
		t.Errorf("the events were %v", got)
	}
}

func TestAFailedChargeIsPaidWhenTheMoneyStillArrives(t *testing.T) {
	t.Parallel()
	w := install(t)
	made := w.charge(t, acme, "k1", 5000)

	w.gateway.FailOneOff(made.Charge.ID)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK || w.chargeStatus(t, made.Charge.ID) != "failed" {
		t.Fatalf("a refused payment left the charge %s (%d)", w.chargeStatus(t, made.Charge.ID), code)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM activity_log WHERE event = ?", "charge.failed"); n != 1 {
		t.Errorf("%d activity entries record the refusal", n)
	}
	// A failed charge is no longer offered at its page, and a payment that does
	// arrive still counts: the money is real.
	again := w.charge(t, acme, "k1", 5000)
	if again.URL != "" || again.Charge.Status != billing.ChargeFailed {
		t.Errorf("a failed charge was offered again: %+v %q", again.Charge, again.URL)
	}
	w.gateway.PayOneOff(made.Charge.ID, 5000)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK || w.chargeStatus(t, made.Charge.ID) != "paid" {
		t.Errorf("a late payment left the charge %s (%d)", w.chargeStatus(t, made.Charge.ID), code)
	}
}

func TestAListenerThatFailsUndoesTheConfirmationAndTheGatewaySendsAgain(t *testing.T) {
	t.Parallel()
	w := install(t)
	made := w.charge(t, acme, "k1", 5000)
	w.gateway.PayOneOff(made.Charge.ID, 5000)

	w.events.fail = errors.New("the wallet is down")
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusInternalServerError {
		t.Fatalf("a Listener that failed answered %d", code)
	}
	if got := w.chargeStatus(t, made.Charge.ID); got != "open" {
		t.Fatalf("the confirmation was not rolled back: %s", got)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM activity_log WHERE event = ?", "charge.paid"); n != 0 {
		t.Errorf("%d activity entries record a payment that was rolled back", n)
	}
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK || w.chargeStatus(t, made.Charge.ID) != "paid" {
		t.Errorf("the gateway's second try answered %d, the charge is %s", code, w.chargeStatus(t, made.Charge.ID))
	}
	if w.events.count(billing.EventChargePaid) != 1 {
		t.Errorf("the events were %v", w.events.names())
	}
}

func TestACheckoutThatFailedIsAskedAgainWithTheSameKey(t *testing.T) {
	t.Parallel()
	w := install(t)
	w.gateway.FailNextChargeCheckout(errors.New("the gateway is down"))

	_, err := w.svc.CreateCharge(context.Background(), operatorOf(t, acme), billing.ChargeRequest{Amount: 5000, Reference: "list:42", Description: "Lista", Key: "k1"})
	if err == nil {
		t.Fatal("a gateway that failed was not an error")
	}
	if n := w.count(t, "SELECT COUNT(*) FROM billing_charges WHERE checkout_url = ?", ""); n != 1 {
		t.Fatalf("the charge was not kept open: %d", n)
	}
	made := w.charge(t, acme, "k1", 5000)
	if made.URL == "" || w.count(t, "SELECT COUNT(*) FROM billing_charges") != 1 {
		t.Errorf("asking again answered %+v %q", made.Charge, made.URL)
	}
}

func TestAChargeThatCannotBeCollectedIsRefusedBeforeItIsWritten(t *testing.T) {
	t.Parallel()
	w := install(t)
	ctx := context.Background()
	op := operatorOf(t, acme)
	good := billing.ChargeRequest{Amount: 100, Reference: "r", Description: "d", Key: "k"}

	for name, mutate := range map[string]func(*billing.ChargeRequest){
		"no amount":          func(r *billing.ChargeRequest) { r.Amount = 0 },
		"a negative one":     func(r *billing.ChargeRequest) { r.Amount = -5 },
		"an absurd one":      func(r *billing.ChargeRequest) { r.Amount = billing.MaxChargeAmount + 1 },
		"no reference":       func(r *billing.ChargeRequest) { r.Reference = " " },
		"no description":     func(r *billing.ChargeRequest) { r.Description = "" },
		"no key":             func(r *billing.ChargeRequest) { r.Key = "" },
		"a long key":         func(r *billing.ChargeRequest) { r.Key = strings.Repeat("k", 121) },
		"a relative return":  func(r *billing.ChargeRequest) { r.ReturnURL = "/back" },
		"another scheme":     func(r *billing.ChargeRequest) { r.CancelURL = "javascript:alert(1)" },
		"an unknown gateway": func(r *billing.ChargeRequest) { r.Provider = "nobody" },
	} {
		in := good
		mutate(&in)
		if _, err := w.svc.CreateCharge(ctx, op, in); err == nil {
			t.Errorf("%s was charged", name)
		}
	}
	if n := w.count(t, "SELECT COUNT(*) FROM billing_charges"); n != 0 {
		t.Errorf("%d charges were written for requests that were refused", n)
	}
}

func TestAHeadlessModuleServesOnlyTheNotificationAddressAndBootsWithNoViews(t *testing.T) {
	t.Parallel()
	w := installWith(t, func(cfg *billing.Config, _ *data.DB, _ *security.SessionStore) []foundation.Migration {
		cfg.Headless = true
		cfg.Providers = nil
		return nil
	})
	routes := 0
	for _, route := range w.router.Routes() {
		if route.Module != w.module.Name() {
			continue
		}
		routes++
		if route.RouteName() != "billing.notifications" {
			t.Errorf("a headless module registered %s", route.RouteName())
		}
	}
	if routes != 1 {
		t.Errorf("a headless module registered %d routes", routes)
	}
	if err := w.module.Boot(context.Background()); err != nil {
		t.Errorf("a headless module needs no view to boot: %v", err)
	}
	if tasks := w.module.Schedule(); len(tasks) != 0 {
		t.Errorf("a headless module scheduled %d tasks", len(tasks))
	}
	made := w.charge(t, acme, "k1", 5000)
	w.gateway.PayOneOff(made.Charge.ID, 5000)
	if code := w.notifyCharge(t, made.Charge.ID); code != http.StatusOK || w.chargeStatus(t, made.Charge.ID) != "paid" {
		t.Errorf("a headless module answered %d", code)
	}
	// A gateway that only collects charges has no invoice to look for: a
	// notification that names no charge is bad, and an unknown order is not found.
	if rec := w.serve(w.gateway.Notification(w.address(), "")); rec.Code != http.StatusBadRequest {
		t.Errorf("a notification naming nothing answered %d", rec.Code)
	}
	if rec := w.serve(w.gateway.Notification(w.address(), "x")); rec.Code != http.StatusBadRequest {
		t.Errorf("a notification naming an invoice to a charge-only gateway answered %d", rec.Code)
	}
}

func TestWithNoChargeProviderAChargeIsRefused(t *testing.T) {
	t.Parallel()
	w := installWith(t, func(cfg *billing.Config, _ *data.DB, _ *security.SessionStore) []foundation.Migration {
		cfg.Headless = true
		cfg.Providers = nil
		cfg.ChargeProviders = nil
		return nil
	})
	_, err := w.svc.CreateCharge(context.Background(), operatorOf(t, acme), billing.ChargeRequest{Amount: 100, Reference: "r", Description: "d", Key: "k"})
	if !errors.Is(err, billing.ErrNoChargeProvider) {
		t.Errorf("a charge with no gateway answered %v", err)
	}
	if n := w.count(t, "SELECT COUNT(*) FROM billing_charges"); n != 0 {
		t.Errorf("%d charges were written", n)
	}
}

func TestTheChargesMigrationGoesDownAndUpAgain(t *testing.T) {
	t.Parallel()
	w := install(t)
	ctx := context.Background()
	all := w.module.Migrations()
	last := all[len(all)-1]
	if last.GetName() != "20261130_0010_create_billing_charges" {
		t.Fatalf("the last migration is %s", last.GetName())
	}
	reversible, ok := last.(migrations.ReversibleMigration)
	if !ok {
		t.Fatal("the charges migration is not reversible")
	}
	if err := reversible.Down(ctx, w.conn); err != nil {
		t.Fatalf("going down: %v", err)
	}
	if _, err := w.sql.Exec("SELECT id FROM billing_charges"); err == nil {
		t.Error("the table is still there after the migration went down")
	}
	if err := last.Up(ctx, w.conn); err != nil {
		t.Fatalf("going up again: %v", err)
	}
	if _, err := w.sql.Exec("SELECT id FROM billing_charges"); err != nil {
		t.Errorf("the table is not back: %v", err)
	}
}
