package lnwallet

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
)

// FundingIntentNotFoundError identifies an absent entry in the wallet's
// funding-intent map. It is not evidence about a finalized channel.
type FundingIntentNotFoundError [32]byte

// Error preserves the diagnostic for callers that log cancellation failures.
func (e FundingIntentNotFoundError) Error() string {
	return fmt.Sprintf("no funding intent found for pendingChannelID(%x)",
		e[:])
}

// MissingFundingIntent returns the pending ID whose lookup proved absence.
func (e FundingIntentNotFoundError) MissingFundingIntent() [32]byte {
	return [32]byte(e)
}

// ReservationError wraps certain errors returned during channel reservation
// that can be sent across the wire to the remote peer. Errors not being
// ReservationErrors will not be sent to the remote in case of a failed channel
// reservation, as they may contain private information.
type ReservationError struct {
	error
}

// A compile time check to ensure ReservationError implements the error
// interface.
var _ error = (*ReservationError)(nil)

// Unwrap returns the wrapped error, so that the sentinels a constructor wraps
// with %w can be matched by callers with errors.Is. Callers inside the daemon
// use it to decide whether to fail a funding flow; the remote peer only ever
// sees Error().
func (e ReservationError) Unwrap() error {
	return e.error
}

// ErrZeroCapacity returns an error indicating the funder attempted to put zero
// funds into the channel.
func ErrZeroCapacity() ReservationError {
	return ReservationError{
		errors.New("zero channel funds"),
	}
}

// ErrChainMismatch returns an error indicating that the initiator tried to
// open a channel for an unknown chain.
func ErrChainMismatch(knownChain,
	unknownChain *chainhash.Hash) ReservationError {
	return ReservationError{
		fmt.Errorf("unknown chain=%v, supported chain=%v",
			unknownChain, knownChain),
	}
}

// ErrFunderBalanceDust returns an error indicating the initial balance of the
// funder is considered dust at the current commitment fee.
func ErrFunderBalanceDust(commitFee, funderBalance,
	minBalance int64) ReservationError {
	return ReservationError{
		fmt.Errorf("funder balance too small (%v) with fee=%v sat, "+
			"minimum=%v sat required", funderBalance,
			commitFee, minBalance),
	}
}

// ErrCsvDelayTooLarge returns an error indicating that the CSV delay was to
// large to be accepted, along with the current max.
func ErrCsvDelayTooLarge(remoteDelay, maxDelay uint16) ReservationError {
	return ReservationError{
		fmt.Errorf("CSV delay too large: %v, max is %v",
			remoteDelay, maxDelay),
	}
}

// ErrCsvDelayZero returns an error indicating that a CSV delay of zero was
// proposed.
func ErrCsvDelayZero() ReservationError {
	return ReservationError{
		errors.New("CSV delay must be greater than zero"),
	}
}

// ErrChanReserveTooSmall returns an error indicating that the channel reserve
// the remote is requiring is too small to be accepted.
func ErrChanReserveTooSmall(reserve, dustLimit btcutil.Amount) ReservationError {
	return ReservationError{
		fmt.Errorf("channel reserve of %v sat is too small, min is %v "+
			"sat", int64(reserve), int64(dustLimit)),
	}
}

// ErrChanReserveTooLarge returns an error indicating that the chan reserve the
// remote is requiring, is too large to be accepted.
func ErrChanReserveTooLarge(reserve,
	maxReserve btcutil.Amount) ReservationError {
	return ReservationError{
		fmt.Errorf("channel reserve is too large: %v sat, max "+
			"is %v sat", int64(reserve), int64(maxReserve)),
	}
}

// ErrNonZeroPushAmount is returned by a remote peer that receives a
// FundingOpen request for a channel with non-zero push amount while
// they have 'rejectpush' enabled.
func ErrNonZeroPushAmount() ReservationError {
	return ReservationError{errors.New("non-zero push amounts are disabled")}
}

// ErrPushAmountTooLarge is returned when the push amount exceeds the channel's
// funding amount, which violates BOLT-02 (push_msat MUST be <=
// 1000 * funding_satoshis).
func ErrPushAmountTooLarge(pushAmt lnwire.MilliSatoshi,
	fundingAmt btcutil.Amount) ReservationError {

	return ReservationError{
		fmt.Errorf("push amount %v exceeds funding amount %v",
			pushAmt, lnwire.NewMSatFromSatoshis(fundingAmt)),
	}
}

// ErrCommitFeeRateTooLargeBase is the sentinel wrapped by
// ErrCommitFeeRateTooLarge, so that a caller inside the daemon can identify
// the rejection with errors.Is instead of matching on the wording of the
// message that goes out to the remote peer.
var ErrCommitFeeRateTooLargeBase = errors.New("commitment fee rate " +
	"unreasonably large")

// ErrCommitFeeRateTooLarge returns an error indicating that the commitment fee
// rate proposed by the channel initiator is unreasonably large, as described by
// BOLT-02.
func ErrCommitFeeRateTooLarge(feeRate,
	maxFeeRate chainfee.SatPerKWeight) ReservationError {

	return ReservationError{
		fmt.Errorf("%w: %v, max is %v",
			ErrCommitFeeRateTooLargeBase, feeRate, maxFeeRate),
	}
}

// ErrBalancesBelowReserveBase is the sentinel wrapped by
// ErrBalancesBelowReserve, so that callers can identify the rejection without
// matching on its message text.
var ErrBalancesBelowReserveBase = errors.New("both initial balances are " +
	"below their channel reserve")

// ErrBalancesBelowReserve returns an error indicating that a channel could
// never be used, because neither party would hold more than the reserve it is
// required to maintain on the initial commitment transaction. BOLT-02 requires
// that we fail a channel whose initial outputs are both at or below the
// reserve the initiator named in open_channel, and a channel where neither
// side can spend is rejected for the same reason.
//
// Both reserves are reported so the message distinguishes the two: ourReserve
// is the reserve the initiator requires of us, and theirReserve is the reserve
// we require of them in accept_channel.
func ErrBalancesBelowReserve(localBalance, theirBalance, ourReserve,
	theirReserve btcutil.Amount) ReservationError {

	return ReservationError{
		fmt.Errorf("%w: to_local %v sat against our reserve %v sat, "+
			"to_remote %v sat against their reserve %v sat",
			ErrBalancesBelowReserveBase, int64(localBalance),
			int64(ourReserve), int64(theirBalance),
			int64(theirReserve)),
	}
}

// ErrMinHtlcTooLarge returns an error indicating that the MinHTLC value the
// remote required is too large to be accepted.
func ErrMinHtlcTooLarge(minHtlc,
	maxMinHtlc lnwire.MilliSatoshi) ReservationError {
	return ReservationError{
		fmt.Errorf("minimum HTLC value is too large: %v, max is %v",
			minHtlc, maxMinHtlc),
	}
}

// ErrMaxHtlcNumTooLarge returns an error indicating that the 'max HTLCs in
// flight' value the remote required is too large to be accepted.
func ErrMaxHtlcNumTooLarge(maxHtlc, maxMaxHtlc uint16) ReservationError {
	return ReservationError{
		fmt.Errorf("maxHtlcs is too large: %d, max is %d",
			maxHtlc, maxMaxHtlc),
	}
}

// ErrMaxHtlcNumTooSmall returns an error indicating that the 'max HTLCs in
// flight' value the remote required is too small to be accepted.
func ErrMaxHtlcNumTooSmall(maxHtlc, minMaxHtlc uint16) ReservationError {
	return ReservationError{
		fmt.Errorf("maxHtlcs is too small: %d, min is %d",
			maxHtlc, minMaxHtlc),
	}
}

// ErrMaxValueInFlightTooSmall returns an error indicating that the 'max HTLC
// value in flight' the remote required is too small to be accepted.
func ErrMaxValueInFlightTooSmall(maxValInFlight,
	minMaxValInFlight lnwire.MilliSatoshi) ReservationError {
	return ReservationError{
		fmt.Errorf("maxValueInFlight too small: %v, min is %v",
			maxValInFlight, minMaxValInFlight),
	}
}

// ErrNumConfsTooLarge returns an error indicating that the number of
// confirmations required for a channel is too large.
func ErrNumConfsTooLarge(numConfs, maxNumConfs uint32) error {
	return ReservationError{
		fmt.Errorf("minimum depth of %d is too large, max is %d",
			numConfs, maxNumConfs),
	}
}

// ErrChanTooSmall returns an error indicating that an incoming channel request
// was too small. We'll reject any incoming channels if they're below our
// configured value for the min channel size we'll accept.
func ErrChanTooSmall(chanSize, minChanSize btcutil.Amount) ReservationError {
	return ReservationError{
		fmt.Errorf("chan size of %v is below min chan size of %v",
			chanSize, minChanSize),
	}
}

// ErrChanTooLarge returns an error indicating that an incoming channel request
// was too large. We'll reject any incoming channels if they're above our
// configured value for the max channel size we'll accept.
func ErrChanTooLarge(chanSize, maxChanSize btcutil.Amount) ReservationError {
	return ReservationError{
		fmt.Errorf("chan size of %v exceeds maximum chan size of %v",
			chanSize, maxChanSize),
	}
}

// ErrCommitFeeRateTooLow returns an error indicating that the commitment fee
// rate proposed by the remote party is below the minimum we accept.
func ErrCommitFeeRateTooLow(feeRate,
	minFeeRate chainfee.SatPerKWeight) ReservationError {

	return ReservationError{
		fmt.Errorf("commitment fee rate of %v is below the minimum "+
			"of %v", feeRate, minFeeRate),
	}
}

// ErrInvalidDustLimit returns an error indicating that a proposed DustLimit
// was rejected.
func ErrInvalidDustLimit(dustLimit btcutil.Amount) ReservationError {
	return ReservationError{
		fmt.Errorf("dust limit %v is invalid", dustLimit),
	}
}

// ErrHtlcIndexAlreadyFailed is returned when the HTLC index has already been
// failed, but has not been committed by our commitment state.
type ErrHtlcIndexAlreadyFailed uint64

// Error returns a message indicating the index that had already been failed.
func (e ErrHtlcIndexAlreadyFailed) Error() string {
	return fmt.Sprintf("HTLC with ID %d has already been failed", e)
}

// ErrHtlcIndexAlreadySettled is returned when the HTLC index has already been
// settled, but has not been committed by our commitment state.
type ErrHtlcIndexAlreadySettled uint64

// Error returns a message indicating the index that had already been settled.
func (e ErrHtlcIndexAlreadySettled) Error() string {
	return fmt.Sprintf("HTLC with ID %d has already been settled", e)
}

// ErrInvalidSettlePreimage is returned when trying to settle an HTLC, but the
// preimage does not correspond to the payment hash.
type ErrInvalidSettlePreimage struct {
	preimage []byte
	rhash    []byte
}

// Error returns an error message with the offending preimage and intended
// payment hash.
func (e ErrInvalidSettlePreimage) Error() string {
	return fmt.Sprintf("Invalid payment preimage %x for hash %x",
		e.preimage, e.rhash)
}

// ErrUnknownHtlcIndex is returned when locally settling or failing an HTLC, but
// the HTLC index is not known to the channel. This typically indicates that the
// HTLC was already settled in a prior commitment.
type ErrUnknownHtlcIndex struct {
	chanID lnwire.ShortChannelID
	index  uint64
}

// Error returns an error logging the channel and HTLC index that was unknown.
func (e ErrUnknownHtlcIndex) Error() string {
	return fmt.Sprintf("No HTLC with ID %d in channel %v",
		e.index, e.chanID)
}
