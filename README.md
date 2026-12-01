<p align="center">
  <img src=".github/logo.svg" alt="Arandu" width="180">
</p>

# Arandu Billing

Billing management for an Arandu application: a catalogue of plans and
coupons, the subscriptions of each account and the date each one is paid
until, and the invoices a payment gateway collects -- with the admin's screens
and the customer's, in English and Brazilian Portuguese.

It ships **no payment gateway**. The application implements the `Provider`
interface as a service of its own, over its gateway's client and its own
merchant account, and hands it to `New`. The package asks it for a checkout
page, believes a notification only after asking it again, and confirms each
invoice once. Balances are not kept here: a plan that sells credits deposits
them in [arandu-wallet](https://github.com/hyz-is/arandu-wallet) through the
optional `walletcredit` listener.

Besides plans, it collects **one-off charges**: an amount the application
computed, owed by an account for something of the application's own, with no
plan behind it. See [One-off charges](#one-off-charges).

## Install

```bash
go get github.com/hyz-is/arandu-billing@v0.1.0
```

## Wire it

An Arandu application registers a module explicitly, in `bootstrap/app.go`.
These are the lines, and the views add one step and its imports below.

The imports, with the other module imports:

```go
import (
	billing "github.com/hyz-is/arandu-billing"

	"your/module/path/app/Services/payments"
)
```

The construction, in `App`, once `NewAppServiceProvider` has returned and the
activity log and the gateway service exist. `New` refuses a wiring that cannot
work and `Configure` has no way to return that error, so the module is built
where the error can leave; the database and the session store are the ones the
framework built from the configuration:

```go
	gateway, err := payments.NewCheckout(cfg.Payments) // the application's own Provider
	if err != nil {
		_ = drivers.Close()
		return nil, err
	}
	billingModule, err := billing.New(billing.Config{
		Prefix:      "/painel",
		AdminPrefix: "/admin/cobranca",
		Paths:       billing.PortuguesePaths,
		Providers:   []billing.Provider{gateway, billing.ManualProvider{Instructions: cfg.PixInstructions}},
		PublicURL:   cfg.App.URL,
		Locale:      "pt-BR",
		Activity:    activityModule.Logger(),
		Listener:    onBilling, // optional: the application's reaction to each event
		Customer:    customerOf, // optional: who pays, for the gateway's page
		Middleware:  []func(http.Handler) http.Handler{permissionModule.Roles()},
	}, drivers.DB, drivers.Sessions)
	if err != nil {
		_ = drivers.Close()
		return nil, err
	}
```

And the registration, in the `WithProviders(...)` chain the builder is made of:

```go
	return Configure(cfg, drivers, app).
		WithProviders(billingModule).
		WithVersion(version, commit).
		Create()
```

Then, once, before the application serves:

```bash
aru migrate
aru vendor:publish --tag=view --apply
aru view:build
```

and import the compiled views beside the other imports:

```go
	_ "your/module/path/storage/framework/views/modules/billing"
	_ "your/module/path/storage/framework/views/modules/billing/admin"
```

Without them the module refuses to boot, and the refusal names the views, the
command and the imports. An application that mounts the account's routes in
its customer panel and the admin's in its operator console, each with its own
guards, calls `billingModule.AccountRoutes(panel)`,
`billingModule.AdminRoutes(console)` and `billingModule.NotificationRoutes(api)`
instead of registering the module's `Routes` whole.

## Implement a Provider

A gateway is four methods, written in the application:

```go
// app/Services/payments/checkout.go
type Checkout struct{ client *gatewayclient.Client }

func (c *Checkout) Name() string { return "gateway" } // the last segment of its notification address

// CreateCheckout asks the gateway for a payment page for one invoice.
func (c *Checkout) CreateCheckout(ctx context.Context, req billing.CheckoutRequest) (billing.Checkout, error) {
	order, err := c.client.CreateOrder(ctx, gatewayclient.Order{
		Number: req.InvoiceID, Description: req.Description, Amount: req.Total,
		MaxInstallments: req.MaxInstallments, ReturnURL: req.ReturnURL,
	})
	if err != nil {
		return billing.Checkout{}, err
	}
	return billing.Checkout{URL: order.PaymentURL, Reference: order.ID}, nil
}

// ParseNotification reads what the gateway posted. Nothing in it is trusted:
// it only names the order.
func (c *Checkout) ParseNotification(r *http.Request) (billing.Notification, error) {
	if err := r.ParseForm(); err != nil || r.PostForm.Get("order_number") == "" {
		return billing.Notification{}, billing.ErrBadNotification
	}
	return billing.Notification{InvoiceID: r.PostForm.Get("order_number"), Reference: r.PostForm.Get("checkout_id")}, nil
}

// QueryStatus asks the gateway itself where the payment stands.
func (c *Checkout) QueryStatus(ctx context.Context, q billing.StatusQuery) (billing.PaymentStatus, error) {
	p, err := c.client.Payment(ctx, q.InvoiceID)
	if err != nil {
		return billing.PaymentStatus{}, err
	}
	state := billing.StatePending
	switch {
	case p.Paid:
		state = billing.StatePaid
	case p.Denied:
		state = billing.StateFailed
	}
	return billing.PaymentStatus{State: state, Amount: p.Amount, Method: p.Method,
		Installments: p.Installments, Reference: p.ID, PaidAt: p.PaidAt, Raw: p.Status}, nil
}
```

What the package does with the answers is the contract:

- `CreateCheckout` is called once per invoice, after the invoice is saved,
  with the amount computed here from the catalogue. The customer is sent to
  `Checkout.URL`; an empty URL shows the invoice page, where a provider that
  implements `PaymentInstructions() string` tells the customer how to pay.
- `ParseNotification` runs on `POST NotificationPrefix + "/" + Name()`, with no
  session and no CSRF token. Its answer only names the invoice (by
  `InvoiceID`, the order number the checkout was given, or by the gateway's
  `Reference`); a request it does not understand wraps `ErrBadNotification` and
  the address answers 400.
- `QueryStatus` is asked before anything is confirmed. Only `StatePaid` with
  `Amount` equal to the invoice's total confirms it; another amount answers 409
  and is kept on the invoice for the admin. `StateFailed` marks the invoice
  failed.
- Confirmation is idempotent: the invoice is claimed by a conditional update,
  and the unique `invoice_id` of the payments holds the same line in the
  database, so one invoice is paid once however many notifications arrive, in
  whatever order, racing or not. A repeated notification answers 200.

### A gateway that holds subscriptions

A gateway with subscriptions of its own keeps the card and renews each cycle by
itself, telling the application by webhook. The gateway is the source of truth
for the money; this package mirrors it. The Provider fills three more fields in
what `ParseNotification` answers, and `PaymentStatus` may carry the gateway's
identifier of the subscription:

```go
billing.Notification{
	Reference:       "ch_123",   // the charge, and nothing else names an invoice
	SubscriptionRef: "sub_456",  // the subscription the gateway holds
	Units:           4,          // the units it charges for; zero says nothing
}
billing.Notification{
	SubscriptionRef:   "sub_456",
	SubscriptionState: billing.SubscriptionPastDue, // about the subscription, not a payment
}
```

`HandleNotification` reads a notification in this order:

1. With a `SubscriptionState` and no invoice named, the subscription found by
   `(provider, SubscriptionRef)`, in whichever account holds it, is taken to that
   state once: `past_due` from active or trialing, `expired` and `canceled` from
   a subscription still served, `active` only while the period it is paid until
   is ahead. The same state again changes nothing; the event and the activity
   entry are the ones `SweepDue` writes; `Units`, when it is above zero, is kept
   too. The answer is a nil invoice and a nil error, and the address answers
   200. An unknown subscription is `ErrNotFound`.
2. An invoice named by `InvoiceID` or by `Reference` is confirmed as always.
   The `SubscriptionRef` of the payment's answer (`PaymentStatus`), or of the
   notification, binds the subscription to the gateway: `Subscription.Provider`
   and `Subscription.ProviderRef`, unique together when not empty.
3. No invoice found, a `Reference` and the `SubscriptionRef` of a subscription
   the gateway holds: the gateway charged a renewal. The invoice is issued here
   with no `CreateCheckout`, for the subscription's cycle and units (`Units` of
   the notification when it is above zero, which is also kept on the
   subscription) at the plan's price and the recurring coupon, and confirmed
   through `QueryStatus` for that `Reference` with the same rule as every
   invoice: only the invoice's total confirms it. The invoice is recorded under
   the charge (`Invoice.ChargeRef`, unique with the provider), so a charge
   repeated or racing is invoiced once, and a subscription already paid for more
   than half a cycle ahead is not invoiced again (nil invoice, 200).

A Provider authenticates what it parses: the state and the units of a
notification are taken as it read them, and only money is asked again.

Changing seats mid-cycle is `SetUnits` (the account) or `SetProviderUnits` (the
gateway said so); neither issues an invoice, because the gateway prorates on its
own side. For tests, `billingtest.Gateway.Renew` makes the in-memory gateway
charge a renewal, `PayCharge` pays it, and `ChargeNotification`,
`StateNotification` and `SubscriptionNotification` build the posts.

The customer's return address (`PublicURL` + `/faturas/{id}/retorno` with the
Portuguese paths) asks the gateway again too, so a payment counts even before
the notification arrives.

`ManualProvider` is the gateway-free one: no page and no notification; the
invoice page shows its `Instructions` and the admin confirms the payment on
the admin's invoices screen. For tests, `billingtest.New("fake")` is an
in-memory gateway: `Pay`, `Fail` and `Refund` say what happened, and
`Notification` builds the post.

## Configuration

| field | required | meaning |
| --- | --- | --- |
| `Providers` | yes, unless `Headless` or `ChargeProviders` is set | the gateways, the application's own; the first is the default |
| `DefaultProvider` | no | the `Name` of the provider a checkout uses |
| `ChargeProviders` | no | the gateways of one-off charges (`ChargeProvider`); the first is the default. A gateway that also sells plans is listed here and in `Providers`, as one value |
| `Headless` | no | the module for its tables, its charges and the notification address alone: no screens, no views to publish, no sweep, and `Providers` may be empty |
| `Prefix` | no | where the account's routes are mounted. Defaults to `/billing` |
| `AdminPrefix` | no | where the admin's routes are mounted. Defaults to `Prefix + /admin` |
| `Paths` | no | the segments of every route; `PortuguesePaths` is the Brazilian set |
| `NotificationPrefix` | no | where the gateways post. Defaults to `/api/billing/notifications` |
| `PageSize` | no | rows per page, 25 by default, refused above 200 |
| `Listener` | no | told about each event, inside the act's transaction |
| `Customer` | no | who pays, for the gateway's page |
| `PublicURL` | no | the application's address, for the return address |
| `Location` | no | the timezone dates are shown in. Defaults to `America/Sao_Paulo` |
| `Activity` | no | arandu-activitylog's logger: every act is recorded under its Grant |
| `Translator`, `Locale`, `TitleSeparator` | no | the sentences and the document title |
| `Middleware`, `AdminMiddleware`, `Chrome` | no | the application's guards and layout |
| `Clock` | no | the time, for a test that holds it still |

There is no tenant to set and there are no prices to set: the tenant of every
statement is the one on the Grant, and every number a business person changes
is a plan's or a coupon's row, written by the application's seeder or on the
admin's screen.

## Routes

With `PortuguesePaths`, the account's side under `Prefix`:

| method | path | name |
| --- | --- | --- |
| `GET` | `/planos` | `billing.plans.index` |
| `POST` | `/planos/{id}/assinar` | `billing.plans.checkout` |
| `POST` | `/planos/{id}/teste-gratis` | `billing.plans.trial` |
| `GET` | `/assinaturas` | `billing.subscriptions.index` |
| `POST` | `/assinaturas/{id}/renovacao` | `billing.subscriptions.renew` |
| `POST` | `/assinaturas/{id}/cancelamento` | `billing.subscriptions.cancel` |
| `DELETE` | `/assinaturas/{id}/cancelamento` | `billing.subscriptions.resume` |
| `GET` | `/faturas` | `billing.invoices.index` |
| `GET` | `/faturas/{id}` | `billing.invoices.show` |
| `GET` | `/faturas/{id}/retorno` | `billing.invoices.return` |

the admin's under `AdminPrefix`: `GET`/`POST /planos`, `GET`/`POST
/planos/{id}`, `GET`/`POST /cupons`, `POST /cupons/{id}`, `GET /assinaturas`,
`POST /assinaturas/{id}/cancelamento`, `GET /faturas`, `POST
/faturas/{id}/pagamento` and `POST /faturas/{id}/cancelamento`; and `POST
NotificationPrefix/{provider}`, `billing.notifications`.

Every route but the notification sits behind `RequireAuth`: a visitor with no
session is sent to `/auth/login` (or wherever the application's guard sends
one), and a handler reads who is asking with `ctx.User()`. A client that asks
for JSON gets JSON from every route.

## Who may do what

| subject | how the application says so | may |
| --- | --- | --- |
| a member of an account | signed in to that account | read the plans, the account's subscriptions and invoices |
| the account's manager | `billing.AccountRole`, or the action `billing.account` through arandu-permission | pay for a plan, start a trial, renew, cancel at the period's end |
| this package, as its system subject | no one can hold it | confirm a payment the gateway reported, sweep the periods that ended and record what a gateway did on its side (`billing.RenewalsRecord`) |
| the application's operator | `billing.OperatorFor(g)`, from a Grant the application's own policy issued for the account | charge the account an amount the application computed (`billing.ChargesCreate`) and read the charge back (`billing.ChargesView`). Nobody else: a member or a manager never names the amount of a charge |
| the platform's admin | `billing.AdminRole`, or the action `billing.admin` | keep the plans and coupons, read every account's subscriptions and invoices, confirm a payment by hand, void an invoice, cancel a subscription at once |

A subject inside somebody else's account through arandu-impersonate is never
the platform's admin there: it acts as the account. A gateway's notification
and the clock's sweep run as this package's own system subject, inside the
invoice's or the subscription's own account.

## The rules

- **Price.** A plan's `Price` is in centavos and buys `IntervalMonths`. A
  percent coupon takes `Value` basis points off, rounded down to the centavo; a
  fixed one takes `Value` centavos, never more than the price. A coupon is
  refused when it is inactive, not yet valid, expired, out of uses, for another
  plan or above the price (`MinPurchase`). A price taken to zero is confirmed at
  once, with no gateway.
- **Billing cycles.** A plan sells its own `IntervalMonths` and the cycles it
  declares in `Cycles`, each a number of months with a discount in basis points
  (`3` months at 500 is 5% off). A payment of `months` costs `Price x months /
  IntervalMonths`, less the cycle's discount, rounded half up to the centavo;
  the coupon then takes its discount off that price. The subscriber picks the
  cycle at checkout (`SubscribeRequest.CycleMonths`, zero is the plan's own
  interval); a cycle the plan does not offer is refused and nothing is issued.
  Every renewal is invoiced in the cycle the subscription already has, at the
  plan's price and discount of the day it is issued. To change cycle, renew with
  `RenewCycle`: it applies to that invoice and, once paid, to every renewal
  after it; the period already paid for stays as it is. A cycle the plan stopped
  offering is refused at renewal until another is chosen.
- **Units.** A plan includes `IncludedUnits` units (seats, members; zero is one)
  in its price and sells each one above them at `UnitPrice` for one
  `IntervalMonths`: `max(units - included, 0) x UnitPrice x months /
  IntervalMonths`, rounded half up. They join the price for the months in the
  subtotal, and the cycle's discount and the coupon take theirs off that
  subtotal (`PriceUnits`; `Price` and `PriceCycle` price no units). A plan with
  no `UnitPrice` refuses units above the included ones. `SubscribeRequest.Units`
  chooses them at checkout; every renewal uses `Subscription.Units`, which
  `SetUnits` changes between 1 and `MaxUnits` for the invoices to come, with no
  invoice and no charge; an invoice already issued keeps its units.
- **Recurring coupons.** `Renewals` is how many renewals after the first
  payment keep the discount; a renewal keeps it even if the coupon was
  deactivated afterwards. `MaxUses` counts first payments.
- **Installments.** A plan offers installments from `InstallmentsFrom` months
  on, one per month of the period, never above `InstallmentsCap` or 12; every
  checkout tells the gateway its `MaxInstallments`.
- **Periods.** A first payment buys `[paid, paid + months)`; an early renewal is
  added to the day already paid until; a payment during the grace (`GraceDays`)
  extends from the day the period ended; a subscription that ended starts again
  on the day it is paid. One month after January 31 is the last day of
  February.
- **The clock.** `Schedule` runs `SweepDue` every fifteen minutes: a period that
  ended goes past due inside the grace and expires after it; a subscription
  whose cancellation was asked for is canceled at the end of its period; a
  trial that ended without a payment expires.

## Events

`Config.Listener` is told, inside the transaction of the act, about
`subscription.trial_started`, `invoice.paid`, `subscription.activated`,
`subscription.renewed`, `subscription.past_due`, `subscription.expired` and
`subscription.canceled`. Each `Event` carries the subscription, the plan with
its `Meta`, the invoice when there is one, and the Grant scoped to the
account. A listener's error rolls the act back, and a gateway's notification
is then answered with an error and sent again.

A one-off charge raises `charge.paid` and `charge.refunded`, each with
`Event.Charge` set and no subscription, plan or invoice; see below.

A plan that sells credits writes `wallet_slug` and `wallet_amount` in its
`Meta`, and the application wraps its listener:

```go
	Listener: walletcredit.Listener(walletModule.Service(), walletcredit.Options{Next: onBilling}),
```

The deposit runs as the wallet's operator of the invoice's own account, under
the idempotency key `billing:invoice:<id>`.

## One-off charges

A plan has a price in the catalogue. A one-off charge has the amount the
application computed -- a list of companies priced by its size, a report, the
top-up of a balance -- and a reference in the application's own words. The
package opens the gateway's checkout, believes the gateway's notification only
after asking it again, confirms the payment once and tells the application,
which decides what it is worth. **It keeps no balance**: credits live in
[arandu-wallet](https://github.com/hyz-is/arandu-wallet), deposited from the
Listener.

Implement `ChargeProvider` as a service of the application's own, over the
gateway's client, and list it in `Config.ChargeProviders`:

```go
type ChargeProvider interface {
	Name() string
	CreateChargeCheckout(ctx context.Context, req ChargeCheckoutRequest) (Checkout, error)
	ParseNotification(r *http.Request) (Notification, error)
	QueryCharge(ctx context.Context, q ChargeCheck) (ChargeReport, error)
}
```

- `CreateChargeCheckout` gets the amount, the description, the customer, the
  return addresses and an `IdempotencyKey`: asking twice with the key must answer
  the same order at the gateway. The checkout must carry no discount of the
  gateway's own.
- `ParseNotification` authenticates the request first -- the signature over the
  raw body -- and answers `Notification.ChargeID` (the order number the checkout
  was given, which is `ChargeCheckoutRequest.ChargeID`) or `Reference` (the
  gateway's own identifier). A request that does not verify wraps
  `ErrBadNotification`; one that verifies and is about nothing the application
  acts on sets `Notification.Ignore`, and is answered 200 with no effect.
- `QueryCharge` answers `ChargeReport`: `StatePending`, `StatePaid` with the
  `Amount` the gateway **received**, `StateFailed`, or `StateRefunded` for a
  charge paid and given back **in full**. A partial refund is reported as
  `StatePaid`: it is not modelled.

The application charges from its own code, after its own policy decided. It
derives the operator of the account from the Grant that policy issued:

```go
operator, err := billing.OperatorFor(g)
result, err := billingModule.Service().CreateCharge(ctx, operator, billing.ChargeRequest{
	Amount:      shortfall,                       // centavos, computed by the application
	Reference:   "list:" + list.ID,               // what the Listener finds its own record by
	Description: "Lista de 120 empresas",         // what the customer reads
	Key:         "list:" + list.ID + ":" + cents, // the same Key is the same charge
	Customer:    billing.Customer{Name: name, Email: email},
	ReturnURL:   origin + "/painel/listas/" + list.ID,
	Meta:        billing.Meta{"list": list.ID},
})
// result.URL is where to send the customer; result.Charge.ID is the order number.
```

`CreateCharge` is idempotent on `Key`: the same key in the same account answers
the charge it created (and asks the gateway again when the first call failed,
with the same key); a key already used for another amount, reference or gateway
is refused with a validation error on `key` and nothing is written. The amount
is between 1 centavo and `MaxChargeAmount`.

A gateway posts to `NotificationPrefix/{provider}`, as for invoices. For a
`ChargeProvider` whose notification names a charge, `Notify` looks the charge up
across accounts, asks the gateway again through `QueryCharge` and acts on its
answer, as this package's system subject, inside the charge's own account:

| the gateway says | the charge | the Listener is told |
| --- | --- | --- |
| paid, `Amount` equal to the charge's | `open` or `failed` becomes `paid`, once | `charge.paid` |
| paid, any other `Amount` | unchanged; the answer is 409 and the gateway's word is kept | nothing |
| refunded | confirmed first if it was not, then `refunded`, once and final | `charge.paid` if new, then `charge.refunded` |
| failed | an `open` charge becomes `failed`; a payment that still arrives confirms it | nothing |
| pending, or anything else | the gateway's word is recorded | nothing |

The Listener runs inside the transaction of the confirmation: what it writes
commits or rolls back with it, and an error answers the gateway 500 so it sends
again. Deposit the credits there, under `"billing:charge:" + e.Charge.ID`, and
undo them on `charge.refunded` through the wallet's `Reverse` (an entry in the
ledger, never a deleted row).

`RefreshCharge(ctx, operator, id)` asks the gateway again from the customer's
return, so a payment counts before the notification arrives; `Charge(ctx,
operator, id)` reads one. Every act is recorded in the activity log
(`charge.created`, `charge.paid`, `charge.failed`, `charge.refunded`).

An application that sells no plan installs the module `Headless` and lists only
a `ChargeProvider`:

```go
billing.New(billing.Config{
	Headless:           true,
	ChargeProviders:    []billing.ChargeProvider{perata},
	NotificationPrefix: "/webhooks", // POST /webhooks/perata
	Listener:           onBilling,
	Activity:           activity.Logger(),
}, db, sessions)
```

and registers only `module.NotificationRoutes(r)`. `billingtest.Gateway` plays a
`ChargeProvider` for a suite: `PayOneOff`, `RefundOneOff`, `FailOneOff`,
`FailNextChargeCheckout`, `OneOffNotification`, `IgnoredNotification`.

## From the application's own code

`billingModule.Service()` is the use cases, each asking the policy:
`ServingSubscriptions(ctx, who)` is what a screen asks before opening what a
plan pays for; `SubscriptionsOf(ctx, g)` answers the same for a Grant the
application's own policy issued for an account (a job, a sync);
`Subscribe(ctx, who, billing.SubscribeRequest{PlanID, Reference: "camera:42"})`
starts a checkout for something inside the account, named by the application.

## The data path

Each entity embeds `model.Model`, and its table is declared once in
`model.go`: `planTable`, `couponTable`, `subscriptionTable`,
`invoiceTable`, `paymentTable`, `couponUsageTable` and `chargeTable`. `aru model:build`
generates `Plans(db)` and its `PlanQuery` into `PlanQuery.go`, and the same for
the others; the files are committed, never edited by hand, and `aru
model:build --check` fails when one is stale. `BillingService` owns the
`*data.DB` and follows `validate -> security.Authorize -> Grant -> Model
terminal`; handlers never hold the database. The lists of every account read
`internal/everytenant`, Global read models no application can import, after
the policy allowed the admin.

## Migrations

`20261023_0001_create_billing_plans`, `20261023_0002_create_billing_coupons`,
`20261023_0003_create_billing_subscriptions`,
`20261023_0004_create_billing_invoices`, `20261023_0005_create_billing_payments`,
`20261023_0006_create_billing_coupon_usages`,
`20261122_0007_add_billing_cycles`, `20261124_0008_add_billing_units`,
`20261124_0009_add_gateway_subscriptions` and
`20261130_0010_create_billing_charges`, applied by `aru migrate`, never at
boot. The last one writes two partial unique indexes
(`WHERE provider_ref <> ''` and `WHERE charge_ref <> ''`), which SQLite and
PostgreSQL both accept.

## Tests

```bash
GOWORK=off go test -race -p 2 ./...
ARANDU_TEST_POSTGRES_DSN="postgres://localhost:5432/arandu_billing_test?sslmode=disable" GOWORK=off go test -race -p 2 ./tests/Feature/
```

## Licence

MIT. See [LICENSE.md](LICENSE.md). Copyright Paulo R. Lima.
