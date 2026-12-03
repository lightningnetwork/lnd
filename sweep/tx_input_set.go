package sweep

import (
	"fmt"
	"math"
	"math/bits"
	"sort"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/tlv"
)

// productGreaterOrEqual compares a*b and c*d without overflowing 64 bits.
func productGreaterOrEqual(a, b, c, d uint64) bool {
	aHi, aLo := bits.Mul64(a, b)
	cHi, cLo := bits.Mul64(c, d)
	if aHi != cHi {
		return aHi > cHi
	}

	return aLo >= cLo
}

// productGreater compares a*b and c*d without overflowing 64 bits.
func productGreater(a, b, c, d uint64) bool {
	aHi, aLo := bits.Mul64(a, b)
	cHi, cLo := bits.Mul64(c, d)
	if aHi != cHi {
		return aHi > cHi
	}

	return aLo > cLo
}

var (
	// ErrNotEnoughInputs is returned when there are not enough wallet
	// inputs to construct a non-dust change output for an input set.
	ErrNotEnoughInputs = fmt.Errorf("not enough inputs")

	// ErrDeadlinesMismatch is returned when the deadlines of the input
	// sets do not match.
	ErrDeadlinesMismatch = fmt.Errorf("deadlines mismatch")

	// ErrDustOutput is returned when the output value is below the dust
	// limit.
	ErrDustOutput = fmt.Errorf("dust output")
)

// InputSet defines an interface that's responsible for filtering a set of
// inputs that can be swept economically.
type InputSet interface {
	// Inputs returns the set of inputs that should be used to create a tx.
	Inputs() []input.Input

	// AddWalletInputs adds wallet inputs to the set until its budget is
	// covered, subject to the wallet input count and transaction weight
	// limits. Inputs that cannot pay for their own weight at the relay fee
	// rate are skipped. Return an error if no input can contribute to fees.
	AddWalletInputs(wallet Wallet,
		relayFeeRate chainfee.SatPerKWeight,
		excludedInputs fn.Set[wire.OutPoint]) error

	// NeedWalletInput returns true if the input set needs more wallet
	// inputs.
	NeedWalletInput() bool

	// DeadlineHeight returns an absolute block height to express the
	// time-sensitivity of the input set. The outputs from a force close tx
	// have different time preferences:
	// - to_local: no time pressure as it can only be swept by us.
	// - first level outgoing HTLC: must be swept before its corresponding
	//   incoming HTLC's CLTV is reached.
	// - first level incoming HTLC: must be swept before its CLTV is
	//   reached.
	// - second level HTLCs: no time pressure.
	// - anchor: for CPFP-purpose anchor, it must be swept before any of
	//   the above CLTVs is reached. For non-CPFP purpose anchor, there's
	//   no time pressure.
	DeadlineHeight() int32

	// Budget givens the total amount that can be used as fees by this
	// input set.
	Budget() btcutil.Amount

	// StartingFeeRate returns the max starting fee rate found in the
	// inputs.
	StartingFeeRate() fn.Option[chainfee.SatPerKWeight]

	// Immediate returns a boolean to indicate whether the tx made from
	// this input set should be published immediately.
	//
	// TODO(yy): create a new method `Params` to combine the informational
	// methods DeadlineHeight, Budget, StartingFeeRate and Immediate.
	Immediate() bool
}

// feeBudget returns the amount the current input set can actually pay in
// fees. Test and alternate input sets retain the configured Budget behavior.
func feeBudget(set InputSet, changePkScript []byte) btcutil.Amount {
	type effectiveBudgeter interface {
		effectiveBudget([]byte) btcutil.Amount
	}

	if set, ok := set.(effectiveBudgeter); ok {
		return set.effectiveBudget(changePkScript)
	}

	return set.Budget()
}

// createWalletTxInput converts a wallet utxo into an object that can be added
// to the other inputs to sweep.
func createWalletTxInput(utxo *lnwallet.Utxo) (input.Input, error) {
	signDesc := &input.SignDescriptor{
		Output: &wire.TxOut{
			PkScript: utxo.PkScript,
			Value:    int64(utxo.Value),
		},
		HashType: txscript.SigHashAll,
	}

	var witnessType input.WitnessType
	switch utxo.AddressType {
	case lnwallet.WitnessPubKey:
		witnessType = input.WitnessKeyHash
	case lnwallet.NestedWitnessPubKey:
		witnessType = input.NestedWitnessKeyHash
	case lnwallet.TaprootPubkey:
		witnessType = input.TaprootPubKeySpend
		signDesc.HashType = txscript.SigHashDefault
	default:
		return nil, fmt.Errorf("unknown address type %v",
			utxo.AddressType)
	}

	// A height hint doesn't need to be set, because we don't monitor these
	// inputs for spend.
	heightHint := uint32(0)

	return input.NewBaseInput(
		&utxo.OutPoint, witnessType, signDesc, heightHint,
	), nil
}

// BudgetInputSet implements the interface `InputSet`. It takes a list of
// pending inputs which share the same deadline height and groups them into a
// set conditionally based on their economical values.
type BudgetInputSet struct {
	// inputs is the set of inputs that have been added to the set after
	// considering their economical contribution.
	inputs []*SweeperInput

	// walletInputs records the exact confirmed wallet outputs appended to
	// fund this set. Their order matches selection order.
	walletInputs []wire.OutPoint

	// deadlineHeight is the height which the inputs in this set must be
	// confirmed by.
	deadlineHeight int32

	// extraBudget is a value that should be allocated to sweep the given
	// set of inputs. This can be used to add extra funds to the sweep
	// transaction, for example to cover fees for additional outputs of
	// custom channels.
	extraBudget btcutil.Amount

	// hasAuxSweeper reports that transaction construction may add an
	// auxiliary output whose principal is unavailable during selection.
	hasAuxSweeper bool

	// maxFeeRate is the publisher's configured child fee-rate ceiling. A
	// zero value leaves direct unit-test sets uncapped.
	maxFeeRate chainfee.SatPerKWeight
}

// Compile-time constraint to ensure budgetInputSet implements InputSet.
var _ InputSet = (*BudgetInputSet)(nil)

// errEmptyInputs is returned when the input slice is empty.
var errEmptyInputs = fmt.Errorf("inputs slice is empty")

const (
	// maxStandardTxWeight is the maximum weight a transaction may have to
	// be accepted into the mempool under the default standardness policy.
	// It mirrors btcd's unexported maxStandardTxWeight.
	maxStandardTxWeight = lntypes.WeightUnit(400_000)

	// maxCPFPChildWeight is the maximum weight allowed for a child tx
	// spending unconfirmed parents under Bitcoin Core's CPFP carve-out
	// package limit (10,000 vB), which cluster mempool removes.
	maxCPFPChildWeight = lntypes.WeightUnit(40_000)

	// sweepTxWeightMargin is the weight reserved for transaction outputs
	// that are not yet known when wallet inputs are selected, such as
	// extra outputs added by the aux sweeper.
	sweepTxWeightMargin = lntypes.WeightUnit(1_000)
)

// validateInputs is used when creating new BudgetInputSet to ensure there are
// no duplicate inputs and they all share the same deadline heights, if set.
func validateInputs(inputs []SweeperInput, deadlineHeight int32) error {
	// Sanity check the input slice to ensure it's non-empty.
	if len(inputs) == 0 {
		return errEmptyInputs
	}

	// inputDeadline tracks the input's deadline height. It will be updated
	// if the input has a different deadline than the specified
	// deadlineHeight.
	inputDeadline := deadlineHeight

	// dedupInputs is a set used to track unique outpoints of the inputs.
	dedupInputs := fn.NewSet(
		// Iterate all the inputs and map the function.
		fn.Map(inputs, func(inp SweeperInput) wire.OutPoint {
			// If the input has a deadline height, we'll check if
			// it's the same as the specified.
			inp.params.DeadlineHeight.WhenSome(func(h int32) {
				// Exit early if the deadlines matched.
				if h == deadlineHeight {
					return
				}

				// Update the deadline height if it's
				// different.
				inputDeadline = h
			})

			return inp.OutPoint()
		})...,
	)

	// Make sure the inputs share the same deadline height when there is
	// one.
	if inputDeadline != deadlineHeight {
		return fmt.Errorf("input deadline height not matched: want "+
			"%d, got %d", deadlineHeight, inputDeadline)
	}

	// Provide a defensive check to ensure that we don't have any duplicate
	// inputs within the set.
	if len(dedupInputs) != len(inputs) {
		return fmt.Errorf("duplicate inputs")
	}

	return nil
}

// NewBudgetInputSet creates a new BudgetInputSet.
func NewBudgetInputSet(inputs []SweeperInput, deadlineHeight int32,
	auxSweeper fn.Option[AuxSweeper]) (*BudgetInputSet, error) {

	// Validate the supplied inputs.
	if err := validateInputs(inputs, deadlineHeight); err != nil {
		return nil, err
	}

	bi := &BudgetInputSet{
		deadlineHeight: deadlineHeight,
		inputs:         make([]*SweeperInput, 0, len(inputs)),
	}

	for _, input := range inputs {
		bi.addInput(input)
	}

	log.Tracef("Created %v", bi.String())

	// Attach an optional budget. This will be a no-op if the auxSweeper
	// is not set.
	if err := bi.attachExtraBudget(auxSweeper); err != nil {
		return nil, err
	}

	// Scope the legacy AuxSweeper selection bypass to sets that carry a
	// non-empty resolution blob or receive positive extra budget. A
	// node-wide AuxSweeper registration alone must not disable rate
	// dilution protection on plain-BTC sweeps, while custom
	// channel sweeps whose value is off-chain retain legacyNeedWalletInput
	// and normal anchors retain the self-funded fast-path in
	// NeedWalletInput.
	if auxSweeper.IsSome() {
		hasBlobs := fn.Any(bi.inputs, func(i *SweeperInput) bool {
			return fn.MapOptionZ(
				i.ResolutionBlob(), func(b tlv.Blob) bool {
					return len(b) > 0
				},
			)
		})
		bi.hasAuxSweeper = hasBlobs || bi.extraBudget > 0
	}

	return bi, nil
}

// attachExtraBudget attaches an extra budget to the input set, if the passed
// aux sweeper is set.
func (b *BudgetInputSet) attachExtraBudget(s fn.Option[AuxSweeper]) error {
	extraBudget, err := fn.MapOptionZ(
		s, func(aux AuxSweeper) fn.Result[btcutil.Amount] {
			return aux.ExtraBudgetForInputs(b.Inputs())
		},
	).Unpack()
	if err != nil {
		return err
	}

	b.extraBudget = extraBudget

	return nil
}

// String returns a human-readable description of the input set.
func (b *BudgetInputSet) String() string {
	inputsDesc := ""
	for _, input := range b.inputs {
		inputsDesc += fmt.Sprintf("\n%v", input)
	}

	return fmt.Sprintf("BudgetInputSet(budget=%v, deadline=%v, "+
		"inputs=[%v])", b.Budget(), b.DeadlineHeight(), inputsDesc)
}

// addInput adds an input to the input set.
func (b *BudgetInputSet) addInput(input SweeperInput) {
	b.inputs = append(b.inputs, &input)
}

// addWalletInput takes a wallet UTXO and adds it as an input to be used as
// budget for the input set.
func (b *BudgetInputSet) addWalletInput(utxo *lnwallet.Utxo) error {
	walletInput, err := createWalletTxInput(utxo)
	if err != nil {
		return err
	}

	b.addWalletTxInput(walletInput, utxo.Value)

	return nil
}

// addWalletTxInput adds an already constructed wallet input to the set.
func (b *BudgetInputSet) addWalletTxInput(walletInput input.Input,
	value btcutil.Amount) {

	pi := SweeperInput{
		Input: walletInput,
		params: Params{
			DeadlineHeight: fn.Some(b.deadlineHeight),
		},
	}
	b.addInput(pi)
	b.walletInputs = append(b.walletInputs, walletInput.OutPoint())

	log.Debugf("Added wallet input to input set: op=%v, amt=%v",
		pi.OutPoint(), value)
}

// WalletInputOutpoints returns the confirmed wallet outputs appended to this
// set in selection order.
func (b *BudgetInputSet) WalletInputOutpoints() []wire.OutPoint {
	return append([]wire.OutPoint(nil), b.walletInputs...)
}

// WalletInputs returns the wallet input objects appended to this set.
func (b *BudgetInputSet) WalletInputs() []input.Input {
	walletOutpoints := fn.NewSet(b.walletInputs...)
	walletInputs := make([]input.Input, 0, len(b.walletInputs))
	for _, sweeperInput := range b.inputs {
		if walletOutpoints.Contains(sweeperInput.OutPoint()) {
			walletInputs = append(walletInputs, sweeperInput.Input)
		}
	}

	return walletInputs
}

// addPreservedWalletInputs adds previously selected wallet fee inputs to a
// replacement set while applying the current relay-value and standard-weight
// checks. Reaggregation also rejects inputs that lower the survivor set's fee
// rate, while an exact accepted transaction retains all of its inputs. It
// returns the number of inputs added.
func (b *BudgetInputSet) addPreservedWalletInputs(
	walletInputs []input.Input, relayFeeRate chainfee.SatPerKWeight,
	excludedInputs fn.Set[wire.OutPoint], addAll bool) (int, error) {

	var estimator input.TxWeightEstimator
	for _, inp := range b.inputs {
		err := inp.WitnessType().AddWeightEstimation(&estimator)
		if err != nil {
			return 0, fmt.Errorf("estimate input weight: %w", err)
		}
		if txOut := inp.RequiredTxOut(); txOut != nil {
			estimator.AddTxOutput(txOut)
		}
	}
	maxWeight := maxStandardTxWeight - sweepTxWeightMargin
	var (
		feeCapacity   btcutil.Amount
		hasRequired   bool
		currentFee    btcutil.Amount
		currentWeight lntypes.WeightUnit
		constructible bool
	)
	rateFilter := !addAll && !b.hasAuxSweeper
	if rateFilter {
		feeCapacity, hasRequired = b.feeCapacity()
		currentFee, currentWeight, constructible = b.childFeeRateState(
			estimator, dummyChangePkScript, feeCapacity,
			hasRequired,
		)
	}

	added := 0
	for _, walletInput := range walletInputs {
		if excludedInputs.Contains(walletInput.OutPoint()) {
			continue
		}

		trial := estimator
		if err := walletInput.WitnessType().AddWeightEstimation(
			&trial,
		); err != nil {
			return added, fmt.Errorf(
				"estimate wallet input weight: %w", err,
			)
		}

		weight := trial.Weight() - estimator.Weight()
		value := btcutil.Amount(walletInput.SignDesc().Output.Value)
		if value <= relayFeeRate.FeeForWeight(weight) {
			continue
		}
		trialWithChange := trial
		trialWithChange.AddP2TROutput()
		if trialWithChange.Weight() > maxWeight {
			continue
		}
		trialCapacity := feeCapacity
		if rateFilter {
			trialCapacity += value
		}
		var (
			trialFee           btcutil.Amount
			trialWeight        lntypes.WeightUnit
			trialConstructible bool
		)
		if rateFilter {
			trialFee, trialWeight, trialConstructible =
				b.childFeeRateState(
					trial, dummyChangePkScript,
					trialCapacity, hasRequired,
				)
		}
		if rateFilter && constructible && !trialConstructible {
			continue
		}
		if rateFilter && constructible && currentFee > 0 {
			if !productGreaterOrEqual(
				uint64(trialFee), uint64(currentWeight),
				uint64(currentFee), uint64(trialWeight),
			) {

				continue
			}
		}

		b.addWalletTxInput(walletInput, value)
		estimator = trial
		feeCapacity = trialCapacity
		if rateFilter {
			currentFee, currentWeight, constructible =
				b.childFeeRateState(
					estimator, dummyChangePkScript,
					feeCapacity, hasRequired,
				)
		}
		added++
		if !addAll && !b.NeedWalletInput() {
			break
		}
	}

	return added, nil
}

// NeedWalletInput returns true if the input set needs more wallet inputs.
//
// A set may need wallet inputs when it has a required output or its total
// value cannot cover its total budget.
func (b *BudgetInputSet) NeedWalletInput() bool {
	if b.hasAuxSweeper {
		return b.legacyNeedWalletInput()
	}

	budget := b.Budget()
	feeCapacity, hasRequired := b.feeCapacity()

	// A normal-only sweep whose own swept inputs already cover its
	// configured budget is not asking to borrow external wallet funds (for
	// example, a non-CPFP anchor whose budget equals its 330-sat value).
	// Do not pull in wallet UTXOs solely to satisfy the change-output dust
	// floor, which would turn an uneconomical output into a wallet-funded
	// sweep. Once a set genuinely needs external funding, continue adding
	// wallet inputs until both the budget and change reserve are covered.
	if !hasRequired && len(b.walletInputs) == 0 && feeCapacity >= budget {
		return false
	}

	funded, constructible := effectiveBudgetForCapacity(
		budget, feeCapacity, hasRequired, dummyChangePkScript,
	)

	log.Debugf("NeedWalletInput: budget=%v, funded=%v, constructible=%v",
		budget, funded, constructible)

	return !constructible || funded < budget
}

// exclusiveGroup returns the shared exclusive group ID if every non-wallet
// input in the set belongs to the same exclusive group.
func (b *BudgetInputSet) exclusiveGroup() fn.Option[uint64] {
	if len(b.inputs) == 0 {
		return fn.None[uint64]()
	}

	walletOutpoints := fn.NewSet(b.walletInputs...)
	var group fn.Option[uint64]
	for _, inp := range b.inputs {
		if walletOutpoints.Contains(inp.OutPoint()) {
			continue
		}
		if inp.params.ExclusiveGroup == nil {
			return fn.None[uint64]()
		}

		eg := *inp.params.ExclusiveGroup
		if group.IsSome() && group.UnwrapOr(0) != eg {
			return fn.None[uint64]()
		}
		group = fn.Some(eg)
	}

	return group
}

// legacyNeedWalletInput preserves the auxiliary-sweeper selection model. The
// generic sweeper does not know an auxiliary output's principal before
// transaction construction, so it cannot apply the ordinary capacity model.
func (b *BudgetInputSet) legacyNeedWalletInput() bool {
	var (
		budgetNeeded     = b.extraBudget
		budgetBorrowable btcutil.Amount
	)

	for _, inp := range b.inputs {
		if inp.RequiredTxOut() != nil {
			budgetNeeded += inp.params.Budget
			continue
		}

		budgetBorrowable += btcutil.Amount(
			inp.SignDesc().Output.Value,
		) - inp.params.Budget
	}

	return budgetBorrowable < budgetNeeded
}

// feeCapacity returns the input value that remains after paying every required
// output, together with whether the transaction has a required output.
func (b *BudgetInputSet) feeCapacity() (btcutil.Amount, bool) {
	var (
		capacity          btcutil.Amount
		hasRequiredOutput bool
	)

	for _, inp := range b.inputs {
		inputValue := btcutil.Amount(inp.SignDesc().Output.Value)
		requiredOutput := inp.RequiredTxOut()
		if requiredOutput != nil {
			hasRequiredOutput = true
			inputValue -= btcutil.Amount(requiredOutput.Value)
		}

		capacity += inputValue
	}

	return capacity, hasRequiredOutput
}

// effectiveBudget returns the configured fee budget that the current normal
// inputs can actually pay. A normal-only sweep also reserves a non-dust change
// output, because consuming every input satoshi would create a transaction
// with no outputs.
func (b *BudgetInputSet) effectiveBudget(
	changePkScript []byte) btcutil.Amount {

	if b.hasAuxSweeper {
		return b.Budget()
	}

	feeCapacity, hasRequiredOutput := b.feeCapacity()
	budget, _ := effectiveBudgetForCapacity(
		b.Budget(), feeCapacity, hasRequiredOutput, changePkScript,
	)

	return budget
}

// effectiveBudgetForCapacity caps the configured budget by the value that can
// pay fees. It also reports whether that budget can construct a child without
// exceeding the configured budget or omitting every output.
func effectiveBudgetForCapacity(configuredBudget, feeCapacity btcutil.Amount,
	hasRequiredOutput bool, changePkScript []byte) (btcutil.Amount, bool) {

	if feeCapacity <= 0 {
		return 0, false
	}

	changeFloor := lnwallet.DustLimitForSize(len(changePkScript))
	if !hasRequiredOutput {
		if feeCapacity <= changeFloor {
			return 0, false
		}

		feeCapacity -= changeFloor
		if feeCapacity < configuredBudget {
			return feeCapacity, true
		}

		return configuredBudget, true
	}

	if feeCapacity <= configuredBudget {
		return feeCapacity, true
	}

	change := feeCapacity - configuredBudget
	if change >= changeFloor {
		return configuredBudget, true
	}

	// Trimming this change would add it to the fee and exceed the request
	// budget. Reduce the funded budget enough to retain a dust output.
	if feeCapacity < changeFloor {
		return 0, false
	}

	return feeCapacity - changeFloor, true
}

// childFeeRateState returns the fee and serialized weight of the child that
// the current funded budget can produce. A required-output sweep may omit a
// dust change output and add its remaining value to the fee.
func (b *BudgetInputSet) childFeeRateState(
	estimator input.TxWeightEstimator,
	changePkScript []byte, feeCapacity btcutil.Amount,
	hasRequiredOutput bool) (btcutil.Amount, lntypes.WeightUnit, bool) {

	withChange := estimator
	withChange.AddTxOutput(&wire.TxOut{PkScript: changePkScript})
	budget, constructible := effectiveBudgetForCapacity(
		b.Budget(), feeCapacity, hasRequiredOutput, changePkScript,
	)
	if !constructible {
		return 0, estimator.Weight(), false
	}

	feeRate := feeRateForBudget(budget, withChange.Weight())
	if b.maxFeeRate > 0 && feeRate > b.maxFeeRate {
		feeRate = b.maxFeeRate
	}
	fee := feeRate.FeeForWeight(withChange.Weight())

	changeFloor := lnwallet.DustLimitForSize(len(changePkScript))
	if !hasRequiredOutput || feeCapacity-fee >= changeFloor {
		return fee, withChange.Weight(), true
	}

	return feeCapacity, estimator.Weight(), true
}

// hasNormalInput return a bool to indicate whether there exists an input that
// doesn't require a TxOut. When an input has no required outputs, it's either a
// wallet input, or an input we want to sweep.
func (b *BudgetInputSet) hasNormalInput() bool {
	for _, inp := range b.inputs {
		if inp.RequiredTxOut() != nil {
			continue
		}

		return true
	}

	return false
}

// walletCandidate is a wallet UTXO considered for a budget input set, along
// with the weight it adds to the sweep transaction.
type walletCandidate struct {
	utxo        *lnwallet.Utxo
	walletInput input.Input
	weight      lntypes.WeightUnit
}

// denserThan returns true if the candidate has a strictly higher value per
// weight unit than other. The ratios are compared exactly by cross
// multiplication, as a rounded fee rate can order two candidates on opposite
// sides of the relay fee threshold incorrectly.
func (c walletCandidate) denserThan(other walletCandidate) bool {
	return productGreater(
		uint64(c.utxo.Value), uint64(other.weight),
		uint64(other.utxo.Value), uint64(c.weight),
	)
}

// unconfParentsTotal returns the deduplicated fee and weight of all
// unconfirmed parent txns referenced by the set's inputs. Unlike
// weightEstimator.tryAddParent, it does not skip parents by feerate so
// AddWalletInputs evaluates true CPFP package-feerate monotonicity.
func (b *BudgetInputSet) unconfParentsTotal() (btcutil.Amount,
	lntypes.WeightUnit) {

	var (
		totalFee    btcutil.Amount
		totalWeight lntypes.WeightUnit
		seen        = make(map[chainhash.Hash]struct{})
	)
	for _, inp := range b.inputs {
		parent := inp.UnconfParent()
		if parent == nil {
			continue
		}

		// Multiple outputs from the same unconfirmed parent tx share
		// one parent fee and weight contribution.
		txHash := inp.OutPoint().Hash
		if _, ok := seen[txHash]; ok {
			continue
		}
		seen[txHash] = struct{}{}

		totalFee += parent.Fee
		totalWeight += parent.Weight
	}

	return totalFee, totalWeight
}

// AddWalletInputs adds wallet inputs to the set until the specified budget is
// met. When sweeping inputs with required outputs, although there's budget
// specified, it cannot be directly spent from these required outputs. Instead,
// we need to borrow budget from other inputs to make the sweep happen.
// There are two sources to borrow from: 1) other inputs, 2) wallet utxos. If
// we are calling this method, it means other inputs cannot cover the specified
// budget, so we need to borrow from wallet utxos.
//
// Wallet UTXOs are considered in order of value per weight unit, highest
// first. For UTXOs of the same address type this is largest first, so the
// budget is covered with the fewest inputs. Selection stops before the sweep
// would exceed the standard transaction weight limit.
// A UTXO that cannot pay for its own added weight at the node's relay fee
// rate is not useful to any relayable sweep and is skipped.
//
// Return an error if none of the set's inputs can contribute to fees.
//
// NOTE: must be called with the wallet lock held via `WithCoinSelectLock`.
func (b *BudgetInputSet) AddWalletInputs(wallet Wallet,
	relayFeeRate chainfee.SatPerKWeight,
	excludedInputs fn.Set[wire.OutPoint]) error {
	// Retrieve wallet utxos. Only consider confirmed utxos to prevent
	// problems around RBF rules for unconfirmed inputs. This currently
	// ignores the configured coin selection strategy.
	utxos, err := wallet.ListUnspentWitnessFromDefaultAccount(
		1, math.MaxInt32,
	)
	if err != nil {
		return fmt.Errorf("list unspent witness: %w", err)
	}

	// Seed a weight estimate with the set's existing inputs. A possible
	// change output is added separately when checking the standardness and
	// actual child-fee-rate bounds.
	var estimator input.TxWeightEstimator
	for _, inp := range b.inputs {
		err := inp.WitnessType().AddWeightEstimation(&estimator)
		if err != nil {
			// Skip inputs that cannot be weighted, the same way the
			// tx generator treats them. They are accounted for by
			// the weight margin.
			log.Errorf("Failed to get weight estimate for "+
				"input=%v: %v", inp.OutPoint(), err)

			continue
		}

		if txOut := inp.RequiredTxOut(); txOut != nil {
			estimator.AddTxOutput(txOut)
		}
	}
	// Measure the weight each UTXO adds to the transaction, without
	// mutating the estimator.
	candidates := make([]walletCandidate, 0, len(utxos))
	for _, utxo := range utxos {
		// A diagnosed output cannot fund a survivor, even when its
		// value density would otherwise make it the first choice.
		if excludedInputs.Contains(utxo.OutPoint) {
			continue
		}

		inp, err := createWalletTxInput(utxo)
		if err != nil {
			return err
		}

		trial := estimator
		err = inp.WitnessType().AddWeightEstimation(&trial)
		if err != nil {
			return fmt.Errorf("estimate wallet input weight: %w",
				err)
		}

		candidates = append(candidates, walletCandidate{
			utxo:        utxo,
			walletInput: inp,
			weight:      trial.Weight() - estimator.Weight(),
		})
	}

	// Consider the UTXOs with the highest value per weight unit first. For
	// UTXOs of the same address type this is largest first, so the fewest
	// inputs cover the budget.
	//
	// TODO(yy): add more choices to CoinSelectionStrategy and use the
	// configured value here.
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].denserThan(candidates[j])
	})

	parentsFee, parentsWeight := b.unconfParentsTotal()
	maxWeight := maxStandardTxWeight - sweepTxWeightMargin
	if parentsWeight > 0 {
		maxWeight = maxCPFPChildWeight - sweepTxWeightMargin
	}
	var (
		feeCapacity   btcutil.Amount
		hasRequired   bool
		currentFee    btcutil.Amount
		currentWeight lntypes.WeightUnit
		constructible = true
	)
	rateFilter := !b.hasAuxSweeper
	if rateFilter {
		feeCapacity, hasRequired = b.feeCapacity()
		currentFee, currentWeight, constructible = b.childFeeRateState(
			estimator, dummyChangePkScript, feeCapacity,
			hasRequired,
		)
	}
	configuredBudget := b.Budget()

	for _, c := range candidates {
		trialEstimator := estimator
		err = c.walletInput.WitnessType().AddWeightEstimation(
			&trialEstimator,
		)
		if err != nil {
			return fmt.Errorf(
				"estimate wallet input weight: %w", err,
			)
		}
		marginalWeight := trialEstimator.Weight() - estimator.Weight()

		// A wallet input must contribute more value than the fee for
		// its actual marginal weight at the minimum relay fee rate.
		// Recalculate this weight after every accepted input because
		// the
		// serialized input count grows at CompactSize boundaries.
		if c.utxo.Value <= relayFeeRate.FeeForWeight(marginalWeight) {
			log.Debugf("Skipped wallet input: input %v "+
				"with value %v cannot pay for weight %v at "+
				"relay fee rate %v", c.utxo.OutPoint,
				c.utxo.Value, marginalWeight, relayFeeRate)

			continue
		}

		// Stop adding wallet inputs once the transaction would exceed
		// the standardness weight limit.
		trialWithChange := trialEstimator
		trialWithChange.AddP2TROutput()
		if trialWithChange.Weight() > maxWeight {
			log.Warnf("Skipped wallet input: tx weight %v would "+
				"exceed %v", trialWithChange.Weight(),
				maxWeight)

			continue
		}

		// A wallet input must not lower the package fee rate of the
		// child (including any unconfirmed parents) that the current
		// funded value can publish. Wait until the current child clears
		// the relay floor so sub-relay initial states can still accept
		// a relay-viable wallet funder. Evaluating the combined package
		// rate is intentionally looser than a child-only check for
		// underfunded anchors so healthy funders can raise the package
		// rate up to MaxFeeRateAllowed.
		trialCapacity := feeCapacity + c.utxo.Value
		var (
			trialFee           btcutil.Amount
			trialWeight        lntypes.WeightUnit
			trialConstructible = true
		)
		if rateFilter {
			trialFee, trialWeight, trialConstructible =
				b.childFeeRateState(
					trialEstimator, dummyChangePkScript,
					trialCapacity, hasRequired,
				)
		}
		if rateFilter && constructible && !trialConstructible {
			continue
		}
		if rateFilter && constructible &&
			currentFee >= relayFeeRate.FeeForWeight(currentWeight) {

			if !productGreaterOrEqual(
				uint64(parentsFee+trialFee),
				uint64(parentsWeight+currentWeight),
				uint64(parentsFee+currentFee),
				uint64(parentsWeight+trialWeight),
			) {

				log.Debugf("Skipped wallet input %v: adding "+
					"value=%v would lower package fee "+
					"rate from fee=%v, weight=%v to "+
					"fee=%v, weight=%v (parentsFee=%v, "+
					"parentsWeight=%v)", c.utxo.OutPoint,
					c.utxo.Value, currentFee, currentWeight,
					trialFee, trialWeight, parentsFee,
					parentsWeight)

				continue
			}
		}

		estimator = trialEstimator
		b.addWalletTxInput(c.walletInput, c.utxo.Value)
		feeCapacity = trialCapacity
		if rateFilter {
			currentFee = trialFee
			currentWeight = trialWeight
			constructible = trialConstructible
		}

		// Return as soon as the configured budget is funded. Further
		// inputs cannot improve the request and may only add weight.
		if !b.NeedWalletInput() {
			return nil
		}
	}

	if b.hasAuxSweeper {
		if !b.hasNormalInput() {
			return ErrNotEnoughInputs
		}

		return nil
	}

	// Exit if the available value cannot construct a sweep within the
	// configured budget.
	if !constructible {
		return ErrNotEnoughInputs
	}

	// If there's at least one input that can contribute to fees, we allow
	// the sweep to continue, even though the full budget can't be met.
	// Maybe later more wallet inputs will become available and we can add
	// them if needed.
	funded, _ := effectiveBudgetForCapacity(
		configuredBudget, feeCapacity, hasRequired, dummyChangePkScript,
	)
	log.Warnf("Not enough wallet UTXOs: need budget=%v, can fund=%v, "+
		"missing at least %v, sweeping anyway...", configuredBudget,
		funded, configuredBudget-funded)

	return nil
}

// Budget returns the total budget of the set.
//
// NOTE: part of the InputSet interface.
func (b *BudgetInputSet) Budget() btcutil.Amount {
	budget := btcutil.Amount(0)
	for _, input := range b.inputs {
		budget += input.params.Budget
	}

	// We'll also tack on the extra budget which will eventually be
	// accounted for by the wallet txns when we're broadcasting.
	return budget + b.extraBudget
}

// DeadlineHeight returns the deadline height of the set.
//
// NOTE: part of the InputSet interface.
func (b *BudgetInputSet) DeadlineHeight() int32 {
	return b.deadlineHeight
}

// Inputs returns the inputs that should be used to create a tx.
//
// NOTE: part of the InputSet interface.
func (b *BudgetInputSet) Inputs() []input.Input {
	inputs := make([]input.Input, 0, len(b.inputs))
	for _, inp := range b.inputs {
		inputs = append(inputs, inp.Input)
	}

	return inputs
}

// StartingFeeRate returns the max starting fee rate found in the inputs.
//
// NOTE: part of the InputSet interface.
func (b *BudgetInputSet) StartingFeeRate() fn.Option[chainfee.SatPerKWeight] {
	maxFeeRate := chainfee.SatPerKWeight(0)
	startingFeeRate := fn.None[chainfee.SatPerKWeight]()

	for _, inp := range b.inputs {
		feerate := inp.params.StartingFeeRate.UnwrapOr(0)
		if feerate > maxFeeRate {
			maxFeeRate = feerate
			startingFeeRate = fn.Some(maxFeeRate)
		}
	}

	return startingFeeRate
}

// Immediate returns whether the inputs should be swept immediately.
//
// NOTE: part of the InputSet interface.
func (b *BudgetInputSet) Immediate() bool {
	for _, inp := range b.inputs {
		// As long as one of the inputs is immediate, the whole set is
		// immediate.
		if inp.params.Immediate {
			return true
		}
	}

	return false
}
