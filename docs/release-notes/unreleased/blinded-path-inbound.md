# Bug Fixes

* A receiver now [builds blinded
  paths](https://github.com/lightningnetwork/lnd/pull/PR_NUMBER) that together
  carry an amount above the capacity of one channel, for BOLT 11 blinded
  invoices and BOLT 12 invoices. It also refuses a blinded invoice above its
  usable inbound, the remote balance minus the remote reserve of the peers of
  its blinded paths. Each channel rounds its usable inbound down to a step of
  one eighth of its capacity. Any node that sends invoice requests, and an RPC
  caller with invoice permission, can learn the inbound of the chosen peers in
  these steps.
