package blindedpath

import (
	"encoding/json"
	"regexp"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/formal/leanvec"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
)

// leanVectorKinds are the vector kinds of formal/lean/bolt12 that this
// package replays.
var leanVectorKinds = []string{
	"base_fee_step",
	"fee_rate_step",
	"path_policies",
	"blinded_path",
}

var (
	matchBaseFee = []leanvec.Matcher{
		{
			Ctor:     "baseFeeOverflow",
			Sentinel: errInvalidBlindedPath,
			Pattern: regexp.MustCompile(`: aggregate base fee ` +
				`overflows uint64$`),
		},
		{
			Ctor:     "baseFeeExceeds",
			Sentinel: errInvalidBlindedPath,
			Pattern: regexp.MustCompile(`: aggregate base fee of ` +
				`\d+ msat exceeds the maximum of ` +
				`4294967295 msat$`),
		},
	}

	matchFeeRate = []leanvec.Matcher{
		{
			Ctor:     "feeRateOverflow",
			Sentinel: errInvalidBlindedPath,
			Pattern: regexp.MustCompile(`: aggregate fee rate ` +
				`overflows uint64$`),
		},
		{
			Ctor:     "feeRateExceeds",
			Sentinel: errInvalidBlindedPath,
			Pattern: regexp.MustCompile(`: aggregate fee rate of ` +
				`\d+ ppm exceeds the maximum of ` +
				`4294967295 ppm$`),
		},
	}

	// noPathPattern is the error of BuildBlindedPaymentPaths when its
	// only route is unusable. The reason is logged, not returned.
	noPathPattern = regexp.MustCompile(
		`^could not build any blinded paths$`,
	)

	matchCltv = []leanvec.Matcher{
		{
			Ctor:     "finalCltvOverflow",
			Sentinel: errInvalidBlindedPath,
			Pattern: regexp.MustCompile(`: final CLTV delta \d+ ` +
				`exceeds the maximum of 65535$`),
		},
		{
			Ctor:     "cltvOverflow",
			Sentinel: errInvalidBlindedPath,
			Pattern: regexp.MustCompile(`: total CLTV delta \d+ ` +
				`exceeds the maximum of 65535$`),
		},
	}
)

// leanErrMatchers maps each Err constructor that a kind can return to its
// Go error.
var leanErrMatchers = map[string][]leanvec.Matcher{
	"base_fee_step": matchBaseFee,
	"fee_rate_step": matchFeeRate,
	"path_policies": append(append(append([]leanvec.Matcher{},
		matchBaseFee...), matchFeeRate...), matchCltv...),
}

// leanPayInfo is the aggregate payinfo, in the layout of the model.
type leanPayInfo struct {
	Base uint32 `json:"base"`
	Rate uint32 `json:"rate"`
	Cltv uint16 `json:"cltv"`
}

// leanRelay is one relay of a path, in path order.
type leanRelay struct {
	Base uint64 `json:"base"`
	Rate uint32 `json:"rate"`
	Cltv uint16 `json:"cltv"`
}

// leanPathIn is the input of path_policies and blinded_path.
type leanPathIn struct {
	MinFinal uint32      `json:"min_final"`
	Relays   []leanRelay `json:"relays"`
}

// leanBaseFeeIn is the input of base_fee_step.
type leanBaseFeeIn struct {
	Cur  uint32 `json:"cur"`
	Base uint64 `json:"base"`
	Rate uint32 `json:"rate"`
}

// leanFeeRateIn is the input of fee_rate_step.
type leanFeeRateIn struct {
	Cur  uint32 `json:"cur"`
	Rate uint32 `json:"rate"`
}

// leanBuildPath runs BuildBlindedPaymentPaths over one route whose relays
// have the policies of in, in path order, and returns its payinfo. The
// policy buffer is the identity, so the payinfo is the aggregate of the
// given policies.
func leanBuildPath(t *testing.T, in *leanPathIn) (*leanPayInfo, error) {
	t.Helper()

	// Node i is the introduction node for i = 0 and the recipient for
	// i = len(in.Relays).
	nodes := make([]route.Vertex, len(in.Relays)+1)
	for i := range nodes {
		_, pub := btcec.PrivKeyFromBytes([]byte{byte(i + 1)})
		nodes[i] = route.NewVertex(pub)
	}

	r := &route.Route{SourcePubKey: nodes[0], Hops: []*route.Hop{}}
	policies := make(map[uint64]*models.ChannelEdgePolicy)
	for i, relay := range in.Relays {
		chanID := uint64(i + 1)
		r.Hops = append(r.Hops, &route.Hop{
			PubKeyBytes: nodes[i+1],
			ChannelID:   chanID,
		})
		policies[chanID] = &models.ChannelEdgePolicy{
			ChannelID:   chanID,
			ToNode:      nodes[i+1],
			FeeBaseMSat: lnwire.MilliSatoshi(relay.Base),
			FeeProportionalMillionths: lnwire.MilliSatoshi(
				relay.Rate,
			),
			TimeLockDelta: relay.Cltv,
			MaxHTLC:       1_000_000_000,
		}
	}

	paths, err := BuildBlindedPaymentPaths(&BuildBlindedPathCfg{
		FindRoutes: func(lnwire.MilliSatoshi) ([]*route.Route, error) {
			return []*route.Route{r}, nil
		},
		FetchChannelEdgesByID: func(chanID uint64) (
			*models.ChannelEdgeInfo, *models.ChannelEdgePolicy,
			*models.ChannelEdgePolicy, error) {

			return nil, policies[chanID], nil, nil
		},
		BestHeight: func() (uint32, error) {
			return 1000, nil
		},
		AddPolicyBuffer: func(p *BlindedHopPolicy) (*BlindedHopPolicy,
			error) {

			return p, nil
		},
		PathID:                  []byte{1, 2, 3},
		ValueMsat:               1000,
		MinFinalCLTVExpiryDelta: in.MinFinal,
		BlocksUntilExpiry:       200,
	})
	if err != nil {
		return nil, err
	}
	if len(paths) != 1 {
		t.Fatalf("got %d paths, want 1", len(paths))
	}

	return &leanPayInfo{
		Base: paths[0].FeeBaseMsat,
		Rate: paths[0].FeeRate,
		Cltv: paths[0].CltvExpiryDelta,
	}, nil
}

// TestBlindedPathLeanVectors replays the vectors of the Lean BOLT 12 model
// (formal/lean/bolt12) against calcNextTotalBaseFee, calcNextTotalFeeRate,
// calcBlindedPathPolicies and BuildBlindedPaymentPaths.
func TestBlindedPathLeanVectors(t *testing.T) {
	t.Parallel()

	observed := make(map[string]string)
	for _, v := range leanvec.Load(t, leanVectorKinds...) {
		var goOutcome string
		switch v.Kind {
		case "base_fee_step":
			var in leanBaseFeeIn
			mustUnmarshal(t, v, &in)
			total, err := calcNextTotalBaseFee(
				in.Cur, lnwire.MilliSatoshi(in.Base), in.Rate,
			)
			goOutcome = leanResult(t, v.Kind, total, err)

		case "fee_rate_step":
			var in leanFeeRateIn
			mustUnmarshal(t, v, &in)
			total, err := calcNextTotalFeeRate(in.Cur, in.Rate)
			goOutcome = leanResult(t, v.Kind, total, err)

		case "path_policies":
			var in leanPathIn
			mustUnmarshal(t, v, &in)
			relays := make(
				[]*record.PaymentRelayInfo, len(in.Relays),
			)
			for i, r := range in.Relays {
				base := lnwire.MilliSatoshi(r.Base)
				relays[i] = &record.PaymentRelayInfo{
					CltvExpiryDelta: r.Cltv,
					FeeRate:         r.Rate,
					BaseFee:         base,
				}
			}
			base, rate, cltv, err := calcBlindedPathPolicies(
				relays, in.MinFinal,
			)
			goOutcome = leanResult(
				t, v.Kind, &leanPayInfo{base, rate, cltv}, err,
			)

		case "blinded_path":
			var in leanPathIn
			mustUnmarshal(t, v, &in)
			info, err := leanBuildPath(t, &in)
			switch {
			case err == nil:
				goOutcome = leanvec.OkOutcome(t, info)

			// The route is dropped for any reason, so every
			// model rejection is the same Go error.
			case noPathPattern.MatchString(err.Error()) &&
				v.Out.Err != "":

				goOutcome = v.ModelOutcome()

			default:
				goOutcome = "err:unclassified(" + err.Error() +
					")"
			}

		default:
			t.Fatalf("unknown kind %q", v.Kind)
		}

		if d := leanvec.Diff(goOutcome, v.ModelOutcome()); d != "" {
			observed[v.ID] = d
		}
	}

	leanvec.Check(t, leanVectorKinds, observed)
}

// leanResult renders the result of a Go function as the model renders it.
func leanResult(t *testing.T, kind string, v any, err error) string {
	if err != nil {
		return leanvec.Classify(err, leanErrMatchers[kind])
	}

	return leanvec.OkOutcome(t, v)
}

// mustUnmarshal decodes the input of v into dst.
func mustUnmarshal(t *testing.T, v leanvec.Vector, dst any) {
	t.Helper()

	if err := json.Unmarshal(v.In, dst); err != nil {
		t.Fatalf("decode input of %s: %v", v.ID, err)
	}
}
