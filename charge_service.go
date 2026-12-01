package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/arandu-io/framework/data"
	"github.com/arandu-io/framework/security"
	"github.com/arandu-io/framework/validation"
	"github.com/hyz-is/arandu-billing/internal/everytenant"
)

// One-off charges: an amount the application computed, collected through a
// ChargeProvider. The application asks its own policy who may buy, derives the
// operator of that account from the Grant it got (OperatorFor), and charges.
// What a paid charge is worth stays the application's: it hears of it in its
// Listener, inside the transaction that confirmed it.

// ErrNoChargeProvider is the refusal of a charge when no ChargeProvider is
// configured, or when the one named is not.
var ErrNoChargeProvider = errors.New("billing: no charge provider is configured")

// ErrNoCheckout is a ChargeProvider that answered a checkout with no address
// to pay at and no reference: the charge is kept open, and asking again with
// the same key asks the gateway again.
var ErrNoCheckout = errors.New("billing: the gateway opened the checkout and answered no address to pay at")

// ChargeRequest is what the application asks to charge.
//
// The fields are explicit: the amount, the reference and the key are the
// application's, and nothing a customer sent reaches them but through the
// application's own code.
type ChargeRequest struct {
	// Amount is what to charge, in centavos of BRL: at least 1 and at most
	// MaxChargeAmount. The application computes it.
	Amount int64
	// Reference is what the application charges for, in its own words
	// ("list:9f2c"). Required, at most 160 characters.
	Reference string
	// Description is the line the customer reads on the gateway's page.
	// Required, at most 255 characters.
	Description string
	// Key names the request: the same Key in the same account is the same
	// charge, whatever number of times and from whatever process it is asked.
	// Put what makes the purchase one -- the order and the amount -- in it.
	// Required, at most 120 characters.
	Key string
	// Provider is the Name of the ChargeProvider that collects it. Empty means
	// the first of Config.ChargeProviders.
	Provider string
	// Customer is who pays, as the application filled it in.
	Customer Customer
	// ReturnURL and CancelURL are the absolute addresses the gateway sends the
	// customer back to, after paying and after giving up. Optional.
	ReturnURL, CancelURL string
	// ExpiresIn is how long the checkout stays payable; zero is the gateway's
	// own default.
	ExpiresIn time.Duration
	// Meta is what the application attaches to the charge; it is stored, handed
	// to the gateway and returned in the Event.
	Meta Meta
}

// ChargeResult is what CreateCharge answered.
type ChargeResult struct {
	// Charge is the charge as it stands: the one this call created, or the one
	// the same Key created before.
	Charge *Charge
	// URL is where to send the customer to pay: the gateway's page, empty when
	// the charge is not open.
	URL string
}

// validate says what in the request cannot be charged.
func (in ChargeRequest) validate() error {
	errs := validation.Errors{}
	if in.Amount < 1 || in.Amount > MaxChargeAmount {
		errs.Add("amount", message("positive"))
	}
	switch {
	case strings.TrimSpace(in.Reference) == "":
		errs.Add("reference", message("required"))
	case len(in.Reference) > maxReferenceLen:
		errs.Add("reference", message("too_long"))
	}
	switch {
	case strings.TrimSpace(in.Description) == "":
		errs.Add("description", message("required"))
	case len(in.Description) > maxDescriptionLen:
		errs.Add("description", message("too_long"))
	}
	switch {
	case strings.TrimSpace(in.Key) == "":
		errs.Add("key", message("required"))
	case len(in.Key) > maxKeyLen:
		errs.Add("key", message("too_long"))
	}
	if !absoluteAddress(in.ReturnURL) {
		errs.Add("return_url", message("url"))
	}
	if !absoluteAddress(in.CancelURL) {
		errs.Add("cancel_url", message("url"))
	}
	if in.ExpiresIn < 0 {
		errs.Add("expires_in", message("not_negative"))
	}
	if errs.Any() {
		return errs
	}
	return nil
}

// absoluteAddress says an optional address is empty or an absolute http(s) one.
func absoluteAddress(address string) bool {
	if address == "" {
		return true
	}
	u, err := url.Parse(address)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && len(address) <= maxURLLen
}

// CreateCharge charges one account an amount the application computed, and
// asks the gateway for the page the customer pays at.
//
// It is idempotent on Key. The same Key in the same account answers the charge
// it created, with its checkout address, and a charge whose gateway call failed
// the first time asks the gateway again -- with the same key, so the gateway
// answers the same order. A Key already used for another amount or another
// reference is refused with a validation error on "key" and nothing is
// written: the Key is what says two requests are one purchase, so it is never
// reused for a different one.
//
// actor is the operator OperatorFor derived from a Grant of the application's
// own policy. Nothing else is let to charge: ChargesCreate is answered for the
// operator alone.
func (s *BillingService) CreateCharge(ctx context.Context, actor security.Subject, in ChargeRequest) (*ChargeResult, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	g, err := security.Authorize(ctx, s.policy, actor, ChargesCreate, Account{TenantID: actor.Tenant})
	if err != nil {
		return nil, err
	}
	providerName := strings.TrimSpace(in.Provider)
	if providerName == "" {
		providerName = s.chargeFallback
	}
	provider := s.chargers[providerName]
	if provider == nil {
		if providerName == "" || len(s.chargers) == 0 {
			return nil, ErrNoChargeProvider
		}
		return nil, validation.Errors{"provider": {message("provider_unknown")}}
	}
	key, reference := strings.TrimSpace(in.Key), strings.TrimSpace(in.Reference)

	charge, err := Charges(s.db).Where("idempotency_key", "=", key).FirstOrFail(ctx, g)
	switch {
	case err == nil:
		if charge.Amount != in.Amount || charge.Reference != reference || charge.Provider != providerName {
			return nil, validation.Errors{"key": {message("key_reused")}}
		}
	case missing(err):
		now := s.now()
		charge, err = Charges(s.db).New()
		if err != nil {
			return nil, err
		}
		if charge.ID, err = newID(); err != nil {
			return nil, err
		}
		charge.TenantID = data.Tenant(g)
		charge.Reference = reference
		charge.Description = strings.TrimSpace(in.Description)
		charge.Amount = in.Amount
		charge.Status = ChargeOpen
		charge.IdempotencyKey = key
		charge.Provider = providerName
		charge.Meta = copyMetaOf(in.Meta)
		charge.CreatedBy = clip(causerOf(actor), maxIdentifierLen)
		charge.CreatedAt, charge.UpdatedAt = now, now
		if _, err := charge.Save(ctx, g); err != nil {
			// Two requests with the same Key raced and the other one wrote first:
			// the unique index refused this one, and the winner is the answer.
			winner, lookup := Charges(s.db).Where("idempotency_key", "=", key).FirstOrFail(ctx, g)
			if lookup != nil {
				return nil, err
			}
			charge = winner
			break
		}
		if err := s.record(ctx, g, actor, activityChargeCreated, "billing_charge", charge.ID, map[string]any{
			"reference": charge.Reference, "amount": charge.Amount, "provider": providerName,
		}); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}

	if charge.Status != ChargeOpen || charge.CheckoutURL != "" {
		return &ChargeResult{Charge: charge, URL: openURL(charge)}, nil
	}
	checkout, err := provider.CreateChargeCheckout(ctx, ChargeCheckoutRequest{
		ChargeID: charge.ID, Tenant: charge.TenantID, Reference: charge.Reference, Description: charge.Description,
		Amount: charge.Amount, IdempotencyKey: charge.IdempotencyKey, Customer: in.Customer,
		ReturnURL: strings.TrimSpace(in.ReturnURL), CancelURL: strings.TrimSpace(in.CancelURL),
		ExpiresIn: in.ExpiresIn, Meta: Meta(copyMeta(charge.Meta)),
	})
	if err != nil {
		return nil, err
	}
	if checkout.URL == "" {
		return nil, ErrNoCheckout
	}
	charge.CheckoutURL = clip(checkout.URL, maxURLLen)
	charge.ProviderRef = clip(checkout.Reference, maxIdentifierLen)
	charge.UpdatedAt = s.now()
	if _, err := charge.Save(ctx, g); err != nil {
		return nil, err
	}
	return &ChargeResult{Charge: charge, URL: charge.CheckoutURL}, nil
}

// openURL is the address a customer pays an open charge at, empty for a charge
// that is not open any more.
func openURL(c *Charge) string {
	if c.Status != ChargeOpen {
		return ""
	}
	return c.CheckoutURL
}

// copyMetaOf is a copy of the application's Meta, never nil.
func copyMetaOf(m Meta) Meta {
	out := Meta{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Charge is one of the operator's account's charges.
func (s *BillingService) Charge(ctx context.Context, actor security.Subject, id string) (*Charge, error) {
	g, err := security.Authorize(ctx, s.policy, actor, ChargesView, Account{TenantID: actor.Tenant})
	if err != nil {
		return nil, err
	}
	charge, err := Charges(s.db).WhereKey(id).FirstOrFail(ctx, g)
	return charge, notFound(err)
}

// RefreshCharge asks the gateway again where one of the account's charges
// stands, and confirms it when it is paid or refunds it when it was given back:
// what the page the gateway sends the customer back to does, so a payment
// counts even before the notification arrives. A charge already paid is only
// asked about a refund.
func (s *BillingService) RefreshCharge(ctx context.Context, actor security.Subject, id string) (*Charge, error) {
	g, err := security.Authorize(ctx, s.policy, actor, ChargesView, Account{TenantID: actor.Tenant})
	if err != nil {
		return nil, err
	}
	charge, err := Charges(s.db).WhereKey(id).FirstOrFail(ctx, g)
	if err != nil {
		return nil, notFound(err)
	}
	provider := s.chargers[charge.Provider]
	if provider == nil || charge.Status == ChargeRefunded {
		return charge, nil
	}
	who := systemSubject(charge.TenantID)
	sg, err := security.Authorize(ctx, s.policy, who, PaymentsConfirm, Account{TenantID: charge.TenantID})
	if err != nil {
		return nil, err
	}
	return s.settleCharge(ctx, sg, who, provider, charge, nil)
}

// Notify is what a gateway's post to its notification address does. The
// provider named reads the request, and
//
//   - a ChargeProvider's notification that names a charge, by ChargeID or by
//     the gateway's Reference, settles that charge: it is looked up across
//     every account, the gateway is asked again where the payment stands, and
//     only then is anything confirmed or refunded -- once, however many times
//     the gateway posts;
//   - any other notification is the invoice's and the subscription's, exactly
//     what HandleNotification does.
//
// The Outcome holds the charge or the invoice as it stands afterwards; both are
// nil for a notification about a subscription, and for a charge of the gateway's
// own that was already paid for. A request the provider does not recognise
// wraps ErrBadNotification; a charge, invoice or provider that is not there is
// ErrNotFound; a payment of another amount than the charge's is
// ErrAmountMismatch.
func (s *BillingService) Notify(ctx context.Context, providerName string, r *http.Request) (Outcome, error) {
	charger, invoicer := s.chargers[providerName], s.providers[providerName]
	var parse func(*http.Request) (Notification, error)
	switch {
	case charger != nil:
		parse = charger.ParseNotification
	case invoicer != nil:
		parse = invoicer.ParseNotification
	default:
		return Outcome{}, ErrNotFound
	}
	n, err := parse(r)
	if err != nil {
		if errors.Is(err, ErrBadNotification) {
			return Outcome{}, err
		}
		return Outcome{}, fmt.Errorf("%w: %v", ErrBadNotification, err)
	}
	if n.Ignore {
		return Outcome{}, nil
	}
	if charger == nil || (invoicer != nil && strings.TrimSpace(n.ChargeID) == "") {
		inv, err := s.invoiceNotified(ctx, invoicer, providerName, &n)
		return Outcome{Invoice: inv}, err
	}

	id, reference := strings.TrimSpace(n.ChargeID), strings.TrimSpace(n.Reference)
	if id == "" && reference == "" {
		return Outcome{}, fmt.Errorf("%w: it names no charge", ErrBadNotification)
	}
	probe, err := security.Authorize(ctx, s.policy, systemSubject(lookupTenant), PaymentsConfirm, Account{})
	if err != nil {
		return Outcome{}, err
	}
	lookup := everytenant.Charges(s.db).Where("provider", "=", providerName)
	if id != "" {
		lookup = lookup.WhereKey(id)
	} else {
		lookup = lookup.Where("provider_ref", "=", reference)
	}
	row, err := lookup.FirstOrFail(ctx, probe)
	if err != nil {
		return Outcome{}, notFound(err)
	}
	who := systemSubject(row.TenantID)
	g, err := security.Authorize(ctx, s.policy, who, PaymentsConfirm, Account{TenantID: row.TenantID})
	if err != nil {
		return Outcome{}, err
	}
	charge, err := Charges(s.db).WhereKey(row.ID).FirstOrFail(ctx, g)
	if err != nil {
		return Outcome{}, notFound(err)
	}
	settled, err := s.settleCharge(ctx, g, who, charger, charge, &n)
	return Outcome{Charge: settled}, err
}

// Outcome is what a notification did: the charge or the invoice it settled.
type Outcome struct {
	// Invoice is the invoice a notification confirmed, nil when it was about a
	// charge, a subscription's state, or a renewal already paid for.
	Invoice *Invoice
	// Charge is the one-off charge a notification settled, nil otherwise.
	Charge *Charge
}

// settleCharge asks the provider where a charge's payment stands and acts on
// the answer: paid for the charge's Amount confirms it, refunded confirms it
// when it was not yet and then refunds it, failed marks an open charge failed,
// anything else records what the gateway said.
func (s *BillingService) settleCharge(ctx context.Context, g security.Grant, who security.Subject, provider ChargeProvider, charge *Charge, n *Notification) (*Charge, error) {
	if charge.Status == ChargeRefunded {
		return charge, nil
	}
	ref := charge.ProviderRef
	if n != nil && strings.TrimSpace(n.Reference) != "" {
		ref = strings.TrimSpace(n.Reference)
	}
	rep, err := provider.QueryCharge(ctx, ChargeCheck{ChargeID: charge.ID, Reference: ref, Amount: charge.Amount, Notification: n})
	if err != nil {
		return nil, err
	}
	if rep.Reference == "" {
		rep.Reference = ref
	}
	switch rep.State {
	case StatePaid, StateRefunded:
		if charge.Status != ChargePaid {
			if rep.Amount != charge.Amount {
				if err := s.noteCharge(ctx, g, charge, "amount_mismatch:"+rep.Raw, rep.Reference); err != nil {
					return nil, err
				}
				return nil, ErrAmountMismatch
			}
			if _, err := s.confirmCharge(ctx, g, who, charge, rep); err != nil {
				return nil, err
			}
		}
		if rep.State == StateRefunded {
			if err := s.refundCharge(ctx, g, who, charge, rep); err != nil {
				return nil, err
			}
		}
		return charge, nil
	case StateFailed:
		if charge.Status != ChargeOpen {
			return charge, s.noteCharge(ctx, g, charge, rep.Raw, rep.Reference)
		}
		now := s.now()
		claimed, err := Charges(s.db).WhereKey(charge.ID).Where("status", "=", string(ChargeOpen)).Update(ctx, g, map[string]any{
			"status": string(ChargeFailed), "provider_status": clip(rep.Raw, maxShortLen), "updated_at": now,
		})
		if err != nil {
			return nil, err
		}
		if claimed > 0 {
			charge.Status, charge.ProviderStatus, charge.UpdatedAt = ChargeFailed, clip(rep.Raw, maxShortLen), now
			if err := s.record(ctx, g, who, activityChargeFailed, "billing_charge", charge.ID, map[string]any{"provider_status": rep.Raw}); err != nil {
				return nil, err
			}
		}
		return charge, nil
	}
	return charge, s.noteCharge(ctx, g, charge, rep.Raw, rep.Reference)
}

// noteCharge keeps what the gateway last said about a charge.
func (s *BillingService) noteCharge(ctx context.Context, g security.Grant, charge *Charge, raw, ref string) error {
	raw, ref = clip(raw, maxShortLen), clip(ref, maxIdentifierLen)
	if raw == charge.ProviderStatus && (ref == "" || ref == charge.ProviderRef) {
		return nil
	}
	values := map[string]any{"provider_status": raw, "updated_at": s.now()}
	if ref != "" {
		values["provider_ref"] = ref
		charge.ProviderRef = ref
	}
	charge.ProviderStatus = raw
	_, err := Charges(s.db).WhereKey(charge.ID).Update(ctx, g, values)
	return err
}

// confirmCharge is the one place a charge becomes paid. It claims the charge
// with a conditional update, so of two confirmations racing -- the notification
// and the customer's return -- one writes and the other finds it paid, and the
// Listener is told once, inside the same transaction: what it writes commits
// or rolls back with the confirmation. It answers whether this call was the one
// that confirmed it.
func (s *BillingService) confirmCharge(ctx context.Context, g security.Grant, actor security.Subject, charge *Charge, rep ChargeReport) (bool, error) {
	now := s.now()
	paidAt := rep.PaidAt.UTC()
	if rep.PaidAt.IsZero() {
		paidAt = now
	}
	first := false
	err := data.Transaction(ctx, s.db, func(ctx context.Context) error {
		claimed, err := Charges(s.db).WhereKey(charge.ID).Where("status", "!=", string(ChargePaid)).Where("status", "!=", string(ChargeRefunded)).Update(ctx, g, map[string]any{
			"status": string(ChargePaid), "paid_at": paidAt, "method": clip(rep.Method, maxShortLen),
			"provider_status": clip(rep.Raw, maxShortLen), "provider_ref": clip(rep.Reference, maxIdentifierLen), "updated_at": now,
		})
		if err != nil {
			return err
		}
		if claimed == 0 {
			return nil
		}
		first = true
		charge.Status, charge.PaidAt, charge.Method = ChargePaid, &paidAt, clip(rep.Method, maxShortLen)
		charge.ProviderStatus, charge.ProviderRef, charge.UpdatedAt = clip(rep.Raw, maxShortLen), clip(rep.Reference, maxIdentifierLen), now
		if err := s.record(ctx, g, actor, activityChargePaid, "billing_charge", charge.ID, map[string]any{
			"reference": charge.Reference, "amount": charge.Amount, "provider": charge.Provider, "method": charge.Method,
		}); err != nil {
			return err
		}
		resource := NewChargeResource(*charge)
		return s.emit(ctx, Event{Name: EventChargePaid, Tenant: charge.TenantID, At: now, Charge: &resource, Grant: g})
	})
	if err != nil {
		return false, err
	}
	if !first {
		fresh, err := Charges(s.db).WhereKey(charge.ID).FirstOrFail(ctx, g)
		if err != nil {
			return false, notFound(err)
		}
		*charge = *fresh
	}
	return first, nil
}

// refundCharge is the one place a paid charge becomes refunded, once, with the
// same claim confirmCharge makes: of two refunds racing one writes, and the
// Listener is told of it alone, inside its transaction.
func (s *BillingService) refundCharge(ctx context.Context, g security.Grant, actor security.Subject, charge *Charge, rep ChargeReport) error {
	now := s.now()
	err := data.Transaction(ctx, s.db, func(ctx context.Context) error {
		claimed, err := Charges(s.db).WhereKey(charge.ID).Where("status", "=", string(ChargePaid)).Update(ctx, g, map[string]any{
			"status": string(ChargeRefunded), "refunded_at": now, "provider_status": clip(rep.Raw, maxShortLen), "updated_at": now,
		})
		if err != nil {
			return err
		}
		if claimed == 0 {
			return nil
		}
		charge.Status, charge.RefundedAt, charge.ProviderStatus, charge.UpdatedAt = ChargeRefunded, &now, clip(rep.Raw, maxShortLen), now
		if err := s.record(ctx, g, actor, activityChargeRefunded, "billing_charge", charge.ID, map[string]any{
			"reference": charge.Reference, "amount": charge.Amount, "provider": charge.Provider,
		}); err != nil {
			return err
		}
		resource := NewChargeResource(*charge)
		return s.emit(ctx, Event{Name: EventChargeRefunded, Tenant: charge.TenantID, At: now, Charge: &resource, Grant: g})
	})
	if err != nil {
		return err
	}
	if charge.Status != ChargeRefunded {
		fresh, err := Charges(s.db).WhereKey(charge.ID).FirstOrFail(ctx, g)
		if err != nil {
			return notFound(err)
		}
		*charge = *fresh
	}
	return nil
}
