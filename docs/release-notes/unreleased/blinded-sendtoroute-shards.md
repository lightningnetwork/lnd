# Improvements

## RPC Updates

* `SendToRouteV2` now [accepts several parts of one payment to a blinded
  path](https://github.com/lightningnetwork/lnd/pull/PR_NUMBER) when the
  final hop sets `total_amt_msat` to the payment total, and `skip_temp_err`
  works for these parts.
