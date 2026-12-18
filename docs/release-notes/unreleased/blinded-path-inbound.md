# Bug Fixes

* lnd no longer issues a blinded invoice that its channels cannot receive.
  For an invoice with an amount, each blinded payment path now needs a last
  peer with an active channel to us that has the full invoice amount as usable
  inbound. Usable inbound is the remote balance minus the remote reserve. The
  invoice lists its blinded paths in random order. When no channel has the
  full amount, `AddInvoice` fails for a BOLT 11 blinded invoice. A BOLT 12
  offer that names our node still gets the single-hop path when our active
  channels together have the inbound. Otherwise the BOLT 12 payer gets an
  `invoice_error`. The smallest refused amount shows a prober our usable
  inbound.
