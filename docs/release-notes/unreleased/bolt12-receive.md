# New Features

## Functional Enhancements

* A node can now [receive BOLT 12
  payments](https://github.com/lightningnetwork/lnd/pull/XXXXX) to its own
  offers. Receive is off by default. To turn it on, set
  `protocol.bolt12-offers` and `db.use-native-sql`. Onion messages and route
  blinding must stay on, and `bitcoin.timelockdelta` must be at most 65,532.
  A node that does not meet these rules refuses to start. KV nodes cannot
  receive BOLT 12 payments. At upgrade, every native SQL node adds the
  `offers` and `bolt12_invoices` tables to its database, also with receive
  off.

  All peers share one node-wide invoice request limit. No peer has its own
  limit yet, so one peer can use the whole limit.

  By default, an offer is blinded: it names no node, and its blinded message
  paths start at a channel peer. If no path through a peer exists, the node
  creates no blinded offer. `CreateOffer` with `public_node_id` creates an
  offer that names the node and has no paths. The `routing.blinding` settings
  shape the offer paths and the blinded payment paths of the invoices.
  `CreateOffer` can override them for one offer with `blinded_path_config`.

  The Invoices sub-server has the offer RPCs `CreateOffer`, `DecodeOffer`,
  `ListOffers`, `DisableOffer` and `EnableOffer`, with REST paths under
  `/v2/invoices/`. The `lncli` commands are `createoffer`, `decodeoffer`,
  `listoffers`, `disableoffer` and `enableoffer`. A disabled offer gets no new
  invoice and takes no new payment, also for an invoice that it issued
  before. The invoice RPCs show BOLT 12 invoices with the `bolt12_detail`
  field.

  The node stores nothing when it answers an invoice request. It stores a
  BOLT 12 invoice at its first HTLC, and `SubscribeInvoices` sends the Open
  event then. An invoice that no HTLC set pays is canceled at its expiry, two
  hours after the node issued it. A payer who sends only partial or failing
  HTLCs can leave one canceled invoice per invoice request until the
  canceled-invoice garbage collection deletes it. `CancelInvoice` cancels
  only a stored BOLT 12 invoice. If the node then deletes the canceled
  invoice, a later payment over the same blinded path can settle it until the
  invoice expires. A failed invoice request gets no `invoice_error` reply.

  The node derives the payment preimages of BOLT 12 invoices from an ECDH
  with the node key, which `signrpc.DeriveSharedKey` also gives. A caller with
  the `signer:generate` permission can therefore derive every BOLT 12
  preimage of the node.

  This release has no BOLT 12 payer, no hold invoices for offers, and no
  offers priced in a currency. The payer side comes in the next major
  release.
