# Upgrade Guide

## v0.5.0

### One-off charges

Run `aru migrate` for `20261130_0010_create_billing_charges`. It adds the table
`billing_charges` and touches nothing else: an application that does not charge
amounts of its own changes nothing and needs nothing.

- `Provider` is unchanged. A gateway that collects charges implements
  `ChargeProvider` and is listed in `Config.ChargeProviders`; one that also sells
  plans is listed in both.
- `BillingService.HandleNotification` is now a call to `Notify`. It answers the
  same invoice for the same requests; for a notification about a charge it
  answers a nil invoice and a nil error. The notification route answers
  `{"id", "status"}` of the charge for a charge.
- `Event` has a new field, `Charge`, nil for every event that is not
  `charge.paid` or `charge.refunded`. A Listener that switches on `Event.Name`
  keeps working; one that reads `Event.Invoice` or `Event.Plan` for every event
  it is not told about already checks the name first.
- `Config.Headless` installs the module without its screens: no view to publish
  and `Providers` may be empty. An application that sells plans leaves it unset.
- The policy has two actions more, `ChargesCreate` and `ChargesView`, answered
  for the operator `OperatorFor(g)` derives and for nobody else. An application
  that lists the module's actions in arandu-permission does not add them: no
  group holds them.

## v0.4.0

### Units

Run `aru migrate`: the migration `20261124_0008_add_billing_units` adds
`billing_plans.included_units` and `unit_price`, `billing_subscriptions.units`
and `billing_invoices.units` and `units_amount`. Nothing is removed, and every
plan, subscription and invoice that exists keeps its price: a plan with no
`UnitPrice` sells no unit beyond the one it includes.

- `Invoice.Subtotal` and `CheckoutRequest.Subtotal` now include
  `UnitsAmount`, the part the units above the included ones cost. For an invoice
  with no units `UnitsAmount` is zero and the fields read as before. A gateway
  that charges `CheckoutRequest.Total` needs no change.
- `PriceCycle` and `Price` are unchanged; `PriceUnits` is `PriceCycle` for a
  number of units.
- `SubscribeRequest.Units` is the number to charge for at checkout; a
  subscription that is being served changes its units with
  `BillingService.SetUnits`, which charges nothing and applies from the next
  invoice.
### Subscriptions a gateway holds

Run `aru migrate` for `20261124_0009_add_gateway_subscriptions`: `provider` and
`provider_ref` on `billing_subscriptions`, `charge_ref` on `billing_invoices`, and
two partial unique indexes. Nothing is removed, and a provider that does not
fill the new fields behaves as before.

- A Provider that holds subscriptions fills `Notification.SubscriptionRef`,
  `Units` and `SubscriptionState`, and `PaymentStatus.SubscriptionRef`; see the
  README. `HandleNotification` may now answer a nil invoice with a nil error (a
  notification about a subscription, or a charge already paid for): code that
  calls it directly checks for it. The notification address answers 200 for it.
- The policy has one more action, `RenewalsRecord`, open to this package's
  system subject only. A test that walks every action lists it.
- `billingtest.Gateway.QueryStatus` also looks a status up by the `Reference`
  asked for, which is how a renewal the gateway charged is paid in tests.

- Republish the views to get the units fields of the plan form:

```sh
aru vendor:publish --tag=view
aru vendor:publish --tag=view --apply
aru view:build
```

## v0.3.0

### Billing cycles

Run `aru migrate`: the migration `20261122_0007_add_billing_cycles` adds
`billing_plans.cycles`, `billing_subscriptions.cycle_months` and
`billing_invoices.cycle_discount`. Nothing is removed, and every plan,
subscription and invoice that exists keeps the plan's own interval.

- A plan sells more than its `IntervalMonths` when `Plan.Cycles` declares the
  cycles (`PlanRequest.Cycles`, or the `cycles` field of the admin's plan form,
  `months=percent` per line). Subscribe in one with
  `SubscribeRequest.CycleMonths`; renew in another with `RenewCycle`. `Renew`
  keeps the subscription's cycle.
- `Invoice.Subtotal` is now the price for the invoice's months before any
  discount, and the new `Invoice.CycleDiscount` is what the cycle took off it:
  `Total` is `Subtotal - CycleDiscount - Discount`. For an invoice with no
  cycle `CycleDiscount` is zero and the three fields read as before. A gateway
  that charges `CheckoutRequest.Total` needs no change; one that prints the
  discount shows `CycleDiscount + Discount`.
- Republish the views to get the `cycles` textarea and the cycle selector:

```sh
aru vendor:publish --tag=view
aru vendor:publish --tag=view --apply
aru view:build
```

## v0.2.1

### The lists are drawn as Kyse's data table now draws them

This release builds against Kyse v0.53.0, whose `DataTable` takes one `State`
where it took a query, a sort, a page and a list of chosen values. The services,
`PageQuery`, `Page`, the routes and the JSON the lists answer do not change. What
changes is `TableState`, `Screen.StatusFilter`, the views and the catalogue.

- `TableState` gains `Rows`, the rows of the page, `PerPage`, how many a page may
  hold, and `Hidden`, the keys of the columns the reader switched off (the `hide`
  parameter). It gains two methods the views hand to the table: `State()`, the
  state every address of the table is built from, and `Pager()`, the page it
  reads its position and its total from. The old fields stay and are filled as
  before.
- `Screen.StatusFilter(options, chosen)` is `Screen.StatusFilter(options)`: the
  status chosen is the table state's now, and the filter no longer carries it.
- The six list views (`subscriptions`, `invoices`, `admin/plans`, `admin/coupons`,
  `admin/subscriptions`, `admin/invoices`) set `Searchable`, `State`, `Paginator`,
  `FullPager` and `HeaderMenu`, and no longer set `Query`, `SearchName`,
  `SortKey`, `SortDir`, `Page`, `Pages` or `Total`, which Kyse removed. A column
  that started hidden (`provider_status` of the admin invoices, `minimum` of the
  coupons) starts shown, because a table with a state hides what the state says,
  and the reader hides it from the columns menu. A project that published the
  views republishes them:

```sh
aru vendor:publish --tag=view
aru vendor:publish --tag=view --apply
aru view:build
```

- `Screen.TableLines` fills the sentences of Kyse's new table from the `table`
  block of the catalogue. `table.showing`, `table.per_page` and `table.page` are
  no longer asked for; `table.filter`, `rows`, `rows_one`, `rows_many`,
  `selected_count`, `rows_per_page`, `first`, `last`, `select_row`, `reset`,
  `clear_filters`, `no_facet_results`, `facet_selected`, `open_menu`, `actions`,
  `toggle_columns`, `asc`, `desc` and `hide` are, and ship in `en` and `pt-BR`.
  An application that overrides the table's words in its own catalogue adds the
  new keys under `billing.table.`; a line it leaves out says the English.

The lists are still searched, ordered and paged by the services with an
allowlist of sort keys, and not by a `pagination.Listing`: moving them means a
new `PageQuery` and a new `Page` for every list, which are this package's public
contract.

## v0.1.0

The first release. `go get github.com/hyz-is/arandu-billing@v0.1.0`, wire it in
`bootstrap/app.go` with the application's own `Provider` (README), run `aru
migrate`, publish the views with `aru vendor:publish --tag=view --apply` and run
`aru view:build`. There is nothing to upgrade from.
