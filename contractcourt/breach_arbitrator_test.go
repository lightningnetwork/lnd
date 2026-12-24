package contractcourt

import (
	"bytes"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntest/channels"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/shachain"
	"github.com/lightningnetwork/lnd/sweep"
	"github.com/lightningnetwork/lnd/tlv"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	defaultTimeout = 10 * time.Second

	breachOutPoints = []wire.OutPoint{
		{
			Hash: [chainhash.HashSize]byte{
				0x51, 0xb6, 0x37, 0xd8, 0xfc, 0xd2, 0xc6, 0xda,
				0x48, 0x59, 0xe6, 0x96, 0x31, 0x13, 0xa1, 0x17,
				0x2d, 0xe7, 0x93, 0xe4, 0xb7, 0x25, 0xb8, 0x4d,
				0x1f, 0xb, 0x4c, 0xf9, 0x9e, 0xc5, 0x8c, 0xe9,
			},
			Index: 9,
		},
		{
			Hash: [chainhash.HashSize]byte{
				0xb7, 0x94, 0x38, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
				0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
				0x4f, 0x2f, 0x6f, 0x25, 0x88, 0xa3, 0xef, 0xb9,
				0x6a, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
			},
			Index: 49,
		},
		{
			Hash: [chainhash.HashSize]byte{
				0x81, 0xb6, 0x37, 0xd8, 0xfc, 0xd2, 0xc6, 0xda,
				0x63, 0x59, 0xe6, 0x96, 0x31, 0x13, 0xa1, 0x17,
				0xd, 0xe7, 0x95, 0xe4, 0xb7, 0x25, 0xb8, 0x4d,
				0x1e, 0xb, 0x4c, 0xfd, 0x9e, 0xc5, 0x8c, 0xe9,
			},
			Index: 23,
		},
	}

	breachKeys = [][]byte{
		{0x04, 0x11, 0xdb, 0x93, 0xe1, 0xdc, 0xdb, 0x8a,
			0x01, 0x6b, 0x49, 0x84, 0x0f, 0x8c, 0x53, 0xbc, 0x1e,
			0xb6, 0x8a, 0x38, 0x2e, 0x97, 0xb1, 0x48, 0x2e, 0xca,
			0xd7, 0xb1, 0x48, 0xa6, 0x90, 0x9a, 0x5c, 0xb2, 0xe0,
			0xea, 0xdd, 0xfb, 0x84, 0xcc, 0xf9, 0x74, 0x44, 0x64,
			0xf8, 0x2e, 0x16, 0x0b, 0xfa, 0x9b, 0x8b, 0x64, 0xf9,
			0xd4, 0xc0, 0x3f, 0x99, 0x9b, 0x86, 0x43, 0xf6, 0x56,
			0xb4, 0x12, 0xa3,
		},
		{0x07, 0x11, 0xdb, 0x93, 0xe1, 0xdc, 0xdb, 0x8a,
			0x01, 0x6b, 0x49, 0x84, 0x0f, 0x8c, 0x53, 0xbc, 0x1e,
			0xb6, 0x8a, 0x38, 0x2e, 0x97, 0xb1, 0x48, 0x2e, 0xca,
			0xd7, 0xb1, 0x48, 0xa6, 0x90, 0x9a, 0x5c, 0xb2, 0xe0,
			0xea, 0xdd, 0xfb, 0x84, 0xcc, 0xf9, 0x74, 0x44, 0x64,
			0xf8, 0x2e, 0x16, 0x0b, 0xfa, 0x9b, 0x8b, 0x64, 0xf9,
			0xd4, 0xc0, 0x3f, 0x99, 0x9b, 0x86, 0x43, 0xf6, 0x56,
			0xb4, 0x12, 0xa3,
		},
		{0x02, 0xce, 0x0b, 0x14, 0xfb, 0x84, 0x2b, 0x1b,
			0xa5, 0x49, 0xfd, 0xd6, 0x75, 0xc9, 0x80, 0x75, 0xf1,
			0x2e, 0x9c, 0x51, 0x0f, 0x8e, 0xf5, 0x2b, 0xd0, 0x21,
			0xa9, 0xa1, 0xf4, 0x80, 0x9d, 0x3b, 0x4d,
		},
		{0x02, 0xce, 0x0b, 0x14, 0xfb, 0x84, 0x2b, 0x1b,
			0x2e, 0x9c, 0x51, 0x0f, 0x8e, 0xf5, 0x2b, 0xd0, 0x21,
			0xa5, 0x49, 0xfd, 0xd6, 0x75, 0xc9, 0x80, 0x75, 0xf1,
			0xa3, 0xa1, 0xf4, 0x80, 0x9d, 0x3b, 0x4d,
		},
	}

	breachedOutputs = []breachedOutput{
		{
			amt:         btcutil.Amount(1e7),
			outpoint:    breachOutPoints[0],
			witnessType: input.CommitmentNoDelay,
			signDesc: input.SignDescriptor{
				SingleTweak: []byte{
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02,
				},
				WitnessScript: []byte{
					0x00, 0x14, 0xee, 0x91, 0x41, 0x7e,
					0x85, 0x6c, 0xde, 0x10, 0xa2, 0x91,
					0x1e, 0xdc, 0xbd, 0xbd, 0x69, 0xe2,
					0xef, 0xb5, 0x71, 0x48,
				},
				Output: &wire.TxOut{
					Value: 5000000000,
					PkScript: []byte{
						0x41, // OP_DATA_65
						0x04, 0xd6, 0x4b, 0xdf, 0xd0,
						0x9e, 0xb1, 0xc5, 0xfe, 0x29,
						0x5a, 0xbd, 0xeb, 0x1d, 0xca,
						0x42, 0x81, 0xbe, 0x98, 0x8e,
						0x2d, 0xa0, 0xb6, 0xc1, 0xc6,
						0xa5, 0x9d, 0xc2, 0x26, 0xc2,
						0x86, 0x24, 0xe1, 0x81, 0x75,
						0xe8, 0x51, 0xc9, 0x6b, 0x97,
						0x3d, 0x81, 0xb0, 0x1c, 0xc3,
						0x1f, 0x04, 0x78, 0x34, 0xbc,
						0x06, 0xd6, 0xd6, 0xed, 0xf6,
						0x20, 0xd1, 0x84, 0x24, 0x1a,
						0x6a, 0xed, 0x8b, 0x63,
						0xa6, // 65-byte signature
						0xac, // OP_CHECKSIG
					},
				},
				HashType: txscript.SigHashAll,
			},
			secondLevelWitnessScript: breachKeys[0],
		},
		{
			amt:         btcutil.Amount(1e7),
			outpoint:    breachOutPoints[0],
			witnessType: input.CommitSpendNoDelayTweakless,
			signDesc: input.SignDescriptor{
				WitnessScript: []byte{
					0x00, 0x14, 0xee, 0x91, 0x41, 0x7e,
					0x85, 0x6c, 0xde, 0x10, 0xa2, 0x91,
					0x1e, 0xdc, 0xbd, 0xbd, 0x69, 0xe2,
					0xef, 0xb5, 0x71, 0x48,
				},
				Output: &wire.TxOut{
					Value: 5000000000,
					PkScript: []byte{
						0x41, // OP_DATA_65
						0x04, 0xd6, 0x4b, 0xdf, 0xd0,
						0x9e, 0xb1, 0xc5, 0xfe, 0x29,
						0x5a, 0xbd, 0xeb, 0x1d, 0xca,
						0x42, 0x81, 0xbe, 0x98, 0x8e,
						0x2d, 0xa0, 0xb6, 0xc1, 0xc6,
						0xa5, 0x9d, 0xc2, 0x26, 0xc2,
						0x86, 0x24, 0xe1, 0x81, 0x75,
						0xe8, 0x51, 0xc9, 0x6b, 0x97,
						0x3d, 0x81, 0xb0, 0x1c, 0xc3,
						0x1f, 0x04, 0x78, 0x34, 0xbc,
						0x06, 0xd6, 0xd6, 0xed, 0xf6,
						0x20, 0xd1, 0x84, 0x24, 0x1a,
						0x6a, 0xed, 0x8b, 0x63,
						0xa6, // 65-byte signature
						0xac, // OP_CHECKSIG
					},
				},
				HashType: txscript.SigHashAll,
			},
			secondLevelWitnessScript: breachKeys[0],
		},
		{
			amt:         btcutil.Amount(2e9),
			outpoint:    breachOutPoints[1],
			witnessType: input.CommitmentRevoke,
			signDesc: input.SignDescriptor{
				SingleTweak: []byte{
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02,
				},
				WitnessScript: []byte{
					0x00, 0x14, 0xee, 0x91, 0x41, 0x7e,
					0x85, 0x6c, 0xde, 0x10, 0xa2, 0x91,
					0x1e, 0xdc, 0xbd, 0xbd, 0x69, 0xe2,
					0xef, 0xb5, 0x71, 0x48,
				},
				Output: &wire.TxOut{
					Value: 5000000000,
					PkScript: []byte{
						0x41, // OP_DATA_65
						0x04, 0xd6, 0x4b, 0xdf, 0xd0,
						0x9e, 0xb1, 0xc5, 0xfe, 0x29,
						0x5a, 0xbd, 0xeb, 0x1d, 0xca,
						0x42, 0x81, 0xbe, 0x98, 0x8e,
						0x2d, 0xa0, 0xb6, 0xc1, 0xc6,
						0xa5, 0x9d, 0xc2, 0x26, 0xc2,
						0x86, 0x24, 0xe1, 0x81, 0x75,
						0xe8, 0x51, 0xc9, 0x6b, 0x97,
						0x3d, 0x81, 0xb0, 0x1c, 0xc3,
						0x1f, 0x04, 0x78, 0x34, 0xbc,
						0x06, 0xd6, 0xd6, 0xed, 0xf6,
						0x20, 0xd1, 0x84, 0x24, 0x1a,
						0x6a, 0xed, 0x8b, 0x63,
						0xa6, // 65-byte signature
						0xac, // OP_CHECKSIG
					},
				},
				HashType: txscript.SigHashAll,
			},
			secondLevelWitnessScript: breachKeys[0],
		},
		{
			amt:         btcutil.Amount(3e4),
			outpoint:    breachOutPoints[2],
			witnessType: input.CommitmentDelayOutput,
			signDesc: input.SignDescriptor{
				SingleTweak: []byte{
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02, 0x02, 0x02, 0x02, 0x02,
					0x02, 0x02,
				},
				WitnessScript: []byte{
					0x00, 0x14, 0xee, 0x91, 0x41, 0x7e,
					0x85, 0x6c, 0xde, 0x10, 0xa2, 0x91,
					0x1e, 0xdc, 0xbd, 0xbd, 0x69, 0xe2,
					0xef, 0xb5, 0x71, 0x48,
				},
				Output: &wire.TxOut{
					Value: 5000000000,
					PkScript: []byte{
						0x41, // OP_DATA_65
						0x04, 0xd6, 0x4b, 0xdf, 0xd0,
						0x9e, 0xb1, 0xc5, 0xfe, 0x29,
						0x5a, 0xbd, 0xeb, 0x1d, 0xca,
						0x42, 0x81, 0xbe, 0x98, 0x8e,
						0x2d, 0xa0, 0xb6, 0xc1, 0xc6,
						0xa5, 0x9d, 0xc2, 0x26, 0xc2,
						0x86, 0x24, 0xe1, 0x81, 0x75,
						0xe8, 0x51, 0xc9, 0x6b, 0x97,
						0x3d, 0x81, 0xb0, 0x1c, 0xc3,
						0x1f, 0x04, 0x78, 0x34, 0xbc,
						0x06, 0xd6, 0xd6, 0xed, 0xf6,
						0x20, 0xd1, 0x84, 0x24, 0x1a,
						0x6a, 0xed, 0x8b, 0x63,
						0xa6, // 65-byte signature
						0xac, // OP_CHECKSIG
					},
				},
				HashType: txscript.SigHashAll,
			},
			secondLevelWitnessScript: breachKeys[0],
		},
	}

	retributionMap = make(map[wire.OutPoint]retributionInfo)
	retributions   = []retributionInfo{
		{
			commitHash: [chainhash.HashSize]byte{
				0xb7, 0x94, 0x38, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
				0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
				0x4f, 0x2f, 0x6f, 0x25, 0x88, 0xa3, 0xef, 0xb9,
				0x6a, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
			},
			chainHash: [chainhash.HashSize]byte{
				0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
				0x4f, 0x2f, 0x6f, 0x25, 0x88, 0xa3, 0xef, 0xb9,
				0xb7, 0x94, 0x38, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
				0x6b, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
			},
			chanPoint:    breachOutPoints[0],
			breachHeight: 337,
			// Set to breachedOutputs 0 and 1 in init()
			breachedOutputs: []breachedOutput{{}, {}},
		},
		{
			commitHash: [chainhash.HashSize]byte{
				0x51, 0xb6, 0x37, 0xd8, 0xfc, 0xd2, 0xc6, 0xda,
				0x48, 0x59, 0xe6, 0x96, 0x31, 0x13, 0xa1, 0x17,
				0x2d, 0xe7, 0x93, 0xe4, 0xb7, 0x25, 0xb8, 0x4d,
				0x1f, 0xb, 0x4c, 0xf9, 0x9e, 0xc5, 0x8c, 0xe9,
			},
			chainHash: [chainhash.HashSize]byte{
				0x4f, 0x2f, 0x6f, 0x25, 0x88, 0xa3, 0xef, 0xb9,
				0xb7, 0x94, 0x39, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
				0x6b, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
				0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
			},
			chanPoint:    breachOutPoints[1],
			breachHeight: 420420,
			// Set to breachedOutputs 1 and 2 in init()
			breachedOutputs: []breachedOutput{{}, {}},
		},
	}
)

func init() {
	// Ensure that breached outputs are initialized before starting tests.
	if err := initBreachedOutputs(); err != nil {
		panic(err)
	}

	// Populate a retribution map to for convenience, to allow lookups by
	// channel point.
	for i := range retributions {
		retInfo := &retributions[i]
		retInfo.breachedOutputs[0] = breachedOutputs[i]
		retInfo.breachedOutputs[1] = breachedOutputs[i+1]

		retributionMap[retInfo.chanPoint] = *retInfo

	}
}

// FailingRetributionStore wraps a RetributionStore and supports controlled
// restarts of the persistent instance. This allows us to test (1) that no
// modifications to the entries are made between calls or through side effects,
// and (2) that the database is actually being persisted between actions.
type FailingRetributionStore interface {
	RetributionStorer

	Restart()
}

// failingRetributionStore is a concrete implementation of a
// FailingRetributionStore. It wraps an underlying RetributionStore and is
// parameterized entirely by a restart function, which is intended to simulate a
// full stop/start of the store.
type failingRetributionStore struct {
	mu sync.Mutex

	rs RetributionStorer

	nextAddErr error

	restart func() RetributionStorer
}

// newFailingRetributionStore creates a new failing retribution store. The given
// restart closure should ensure that it is reloading its contents from the
// persistent source.
func newFailingRetributionStore(
	restart func() RetributionStorer) *failingRetributionStore {

	return &failingRetributionStore{
		mu:      sync.Mutex{},
		rs:      restart(),
		restart: restart,
	}
}

// FailNextAdd instructs the retribution store to return the provided error. If
// the error is nil, a generic default will be used.
func (frs *failingRetributionStore) FailNextAdd(err error) {
	if err == nil {
		err = errors.New("retribution store failed")
	}

	frs.mu.Lock()
	frs.nextAddErr = err
	frs.mu.Unlock()
}

func (frs *failingRetributionStore) Restart() {
	frs.mu.Lock()
	frs.rs = frs.restart()
	frs.mu.Unlock()
}

// Add forwards the call to the underlying retribution store, unless this Add
// has been previously instructed to fail.
func (frs *failingRetributionStore) Add(retInfo *retributionInfo) error {
	frs.mu.Lock()
	defer frs.mu.Unlock()

	if frs.nextAddErr != nil {
		err := frs.nextAddErr
		frs.nextAddErr = nil
		return err
	}

	return frs.rs.Add(retInfo)
}

func (frs *failingRetributionStore) IsBreached(chanPoint *wire.OutPoint) (bool, error) {
	frs.mu.Lock()
	defer frs.mu.Unlock()

	return frs.rs.IsBreached(chanPoint)
}

func (frs *failingRetributionStore) Remove(key *wire.OutPoint) error {
	frs.mu.Lock()
	defer frs.mu.Unlock()

	return frs.rs.Remove(key)
}

func (frs *failingRetributionStore) ForAll(cb func(*retributionInfo) error,
	reset func()) error {

	frs.mu.Lock()
	defer frs.mu.Unlock()

	return frs.rs.ForAll(cb, reset)
}

// Parse the pubkeys in the breached outputs.
func initBreachedOutputs() error {
	for i := range breachedOutputs {
		bo := &breachedOutputs[i]

		// Parse the sign descriptor's pubkey.
		pubkey, err := btcec.ParsePubKey(breachKeys[i])
		if err != nil {
			return fmt.Errorf("unable to parse pubkey: %v",
				breachKeys[i])
		}
		bo.signDesc.KeyDesc.PubKey = pubkey
	}

	return nil
}

// Test that breachedOutput Encode/Decode works.
func TestBreachedOutputSerialization(t *testing.T) {
	for i := range breachedOutputs {
		bo := &breachedOutputs[i]

		var buf bytes.Buffer

		if err := bo.Encode(&buf); err != nil {
			t.Fatalf("unable to serialize breached output [%v]: %v",
				i, err)
		}

		desBo := &breachedOutput{}
		if err := desBo.Decode(&buf); err != nil {
			t.Fatalf("unable to deserialize "+
				"breached output [%v]: %v", i, err)
		}

		if !reflect.DeepEqual(bo, desBo) {
			t.Fatalf("original and deserialized "+
				"breached outputs not equal:\n"+
				"original     : %+v\n"+
				"deserialized : %+v\n",
				bo, desBo)
		}
	}
}

// Test that retribution Encode/Decode works.
func TestRetributionSerialization(t *testing.T) {
	for i := range retributions {
		ret := &retributions[i]

		var buf bytes.Buffer

		if err := ret.Encode(&buf); err != nil {
			t.Fatalf("unable to serialize retribution [%v]: %v",
				i, err)
		}

		desRet := &retributionInfo{}
		if err := desRet.Decode(&buf); err != nil {
			t.Fatalf("unable to deserialize retribution [%v]: %v",
				i, err)
		}

		if !reflect.DeepEqual(ret, desRet) {
			t.Fatalf("original and deserialized "+
				"retribution infos not equal:\n"+
				"original     : %+v\n"+
				"deserialized : %+v\n",
				ret, desRet)
		}
	}
}

// TestRetributionSerializationLegacyDelay verifies that a retribution written
// before the remote-delay suffix remains readable.
func TestRetributionSerializationLegacyDelay(t *testing.T) {
	t.Parallel()

	ret := copyRetInfo(&retributions[0])
	ret.remoteDelay = 144

	var buf bytes.Buffer
	require.NoError(t, ret.Encode(&buf))
	encoded := buf.Bytes()
	require.GreaterOrEqual(t, len(encoded), 4)

	var restored retributionInfo
	require.NoError(
		t, restored.Decode(bytes.NewReader(encoded[:len(encoded)-4])),
	)
	require.Zero(t, restored.remoteDelay)

	require.NoError(t, restored.Decode(bytes.NewReader(encoded)))
	require.Equal(t, uint32(144), restored.remoteDelay)
}

// copyRetInfo creates a complete copy of the given retributionInfo.
func copyRetInfo(retInfo *retributionInfo) *retributionInfo {
	nOutputs := len(retInfo.breachedOutputs)

	ret := &retributionInfo{
		commitHash:      retInfo.commitHash,
		chainHash:       retInfo.chainHash,
		chanPoint:       retInfo.chanPoint,
		breachHeight:    retInfo.breachHeight,
		remoteDelay:     retInfo.remoteDelay,
		breachedOutputs: make([]breachedOutput, nOutputs),
	}

	for i := range retInfo.breachedOutputs {
		ret.breachedOutputs[i] = retInfo.breachedOutputs[i]
	}

	return ret
}

// mockRetributionStore implements the RetributionStore interface and is backed
// by an in-memory map. Access to the internal state is provided by a mutex.
// TODO(cfromknecht) extend to support and test controlled failures.
type mockRetributionStore struct {
	mu       sync.Mutex
	state    map[wire.OutPoint]*retributionInfo
	finalTxs map[wire.OutPoint]*wire.MsgTx
}

func newMockRetributionStore() *mockRetributionStore {
	return &mockRetributionStore{
		mu:       sync.Mutex{},
		state:    make(map[wire.OutPoint]*retributionInfo),
		finalTxs: make(map[wire.OutPoint]*wire.MsgTx),
	}
}

func (rs *mockRetributionStore) Add(retInfo *retributionInfo) error {
	rs.mu.Lock()
	rs.state[retInfo.chanPoint] = copyRetInfo(retInfo)
	rs.mu.Unlock()

	return nil
}

func (rs *mockRetributionStore) IsBreached(chanPoint *wire.OutPoint) (bool, error) {
	rs.mu.Lock()
	_, ok := rs.state[*chanPoint]
	rs.mu.Unlock()

	return ok, nil
}

func (rs *mockRetributionStore) Finalize(chanPoint *wire.OutPoint,
	finalTx *wire.MsgTx) error {

	rs.mu.Lock()
	rs.finalTxs[*chanPoint] = finalTx
	rs.mu.Unlock()

	return nil
}

func (rs *mockRetributionStore) GetFinalizedTxn(
	chanPoint *wire.OutPoint) (*wire.MsgTx, error) {

	rs.mu.Lock()
	finalTx := rs.finalTxs[*chanPoint]
	rs.mu.Unlock()

	return finalTx, nil
}

func (rs *mockRetributionStore) Remove(key *wire.OutPoint) error {
	rs.mu.Lock()
	delete(rs.state, *key)
	delete(rs.finalTxs, *key)
	rs.mu.Unlock()

	return nil
}

func (rs *mockRetributionStore) ForAll(cb func(*retributionInfo) error,
	reset func()) error {

	rs.mu.Lock()
	defer rs.mu.Unlock()

	reset()
	for _, retInfo := range rs.state {
		if err := cb(copyRetInfo(retInfo)); err != nil {
			return err
		}
	}

	return nil
}

var retributionStoreTestSuite = []struct {
	name string
	test func(FailingRetributionStore, *testing.T)
}{
	{
		"Initialization",
		testRetributionStoreInit,
	},
	{
		"Add/Remove",
		testRetributionStoreAddRemove,
	},
	{
		"Persistence",
		testRetributionStorePersistence,
	},
	{
		"Overwrite",
		testRetributionStoreOverwrite,
	},
	{
		"RemoveEmpty",
		testRetributionStoreRemoveEmpty,
	},
}

// TestMockRetributionStore instantiates a mockRetributionStore and tests its
// behavior using the general RetributionStore test suite.
func TestMockRetributionStore(t *testing.T) {
	for _, test := range retributionStoreTestSuite {
		t.Run(
			"mockRetributionStore."+test.name,
			func(tt *testing.T) {
				mrs := newMockRetributionStore()
				frs := newFailingRetributionStore(
					func() RetributionStorer { return mrs },
				)
				test.test(frs, tt)
			},
		)
	}
}

// TestChannelDBRetributionStore instantiates a retributionStore backed by a
// channeldb.DB, and tests its behavior using the general RetributionStore test
// suite.
func TestChannelDBRetributionStore(t *testing.T) {
	// Finally, instantiate retribution store and execute RetributionStore
	// test suite.
	for _, test := range retributionStoreTestSuite {
		t.Run(
			"channeldbDBRetributionStore."+test.name,
			func(tt *testing.T) {
				db := channeldb.OpenForTesting(t, t.TempDir())

				restartDb := func() RetributionStorer {
					// Close and reopen channeldb
					if err := db.Close(); err != nil {
						t.Fatalf("unable to close "+
							"channeldb during "+
							"restart: %v",
							err)
					}
					db = channeldb.OpenForTesting(
						t, db.Path(),
					)

					return NewRetributionStore(db)
				}

				frs := newFailingRetributionStore(restartDb)
				test.test(frs, tt)
			},
		)
	}
}

// countRetributions uses a retribution store's ForAll to count the number of
// elements emitted from the store.
func countRetributions(t *testing.T, rs RetributionStorer) int {
	count := 0
	err := rs.ForAll(func(_ *retributionInfo) error {
		count++
		return nil
	}, func() {
		count = 0
	})
	require.NoError(t, err, "unable to list retributions in db")
	return count
}

// testRetributionStoreAddRemove executes a generic test suite for any concrete
// implementation of the RetributionStore interface. This test adds all
// retributions to the store, confirms that they are all present, and then
// removes each one individually.  Between each addition or removal, the number
// of elements in the store is checked to ensure that it only changes by one.
func testRetributionStoreAddRemove(frs FailingRetributionStore, t *testing.T) {
	// Make sure that a new retribution store is actually empty.
	if count := countRetributions(t, frs); count != 0 {
		t.Fatalf("expected 0 retributions, found %v", count)
	}

	// Add all retributions, check that ForAll returns the correct
	// information, and then remove all retributions.
	testRetributionStoreAdds(frs, t, false)
	testRetributionStoreForAll(frs, t, false)
	testRetributionStoreRemoves(frs, t, false)
}

// testRetributionStorePersistence executes the same general test as
// testRetributionStoreAddRemove, except that it also restarts the store between
// each operation to ensure that the results are properly persisted.
func testRetributionStorePersistence(frs FailingRetributionStore, t *testing.T) {
	// Make sure that a new retribution store is still empty after failing
	// right off the bat.
	frs.Restart()
	if count := countRetributions(t, frs); count != 0 {
		t.Fatalf("expected 1 retributions, found %v", count)
	}

	// Insert all retributions into the database, restarting and checking
	// between subsequent calls to test that each intermediate additions are
	// persisted.
	testRetributionStoreAdds(frs, t, true)

	// After all retributions have been inserted, verify that the store
	// emits a distinct set of retributions that are equivalent to the test
	// vector.
	testRetributionStoreForAll(frs, t, true)

	// Remove all retributions from the database, restarting and checking
	// between subsequent calls to test that each intermediate removals are
	// persisted.
	testRetributionStoreRemoves(frs, t, true)
}

// testRetributionStoreInit ensures that a retribution store is always
// initialized with no retributions.
func testRetributionStoreInit(frs FailingRetributionStore, t *testing.T) {
	// Make sure that a new retribution store starts empty.
	if count := countRetributions(t, frs); count != 0 {
		t.Fatalf("expected 0 retributions, found %v", count)
	}
}

// testRetributionStoreRemoveEmpty ensures that a retribution store will not
// fail or panic if it is instructed to remove an entry while empty.
func testRetributionStoreRemoveEmpty(frs FailingRetributionStore, t *testing.T) {
	testRetributionStoreRemoves(frs, t, false)
}

// testRetributionStoreOverwrite ensures that attempts to write retribution
// information regarding a channel point that already exists does not change the
// total number of entries held by the retribution store.
func testRetributionStoreOverwrite(frs FailingRetributionStore, t *testing.T) {
	// Initially, add all retributions to store.
	testRetributionStoreAdds(frs, t, false)

	// Overwrite the initial entries again.
	for i, retInfo := range retributions {
		if err := frs.Add(&retInfo); err != nil {
			t.Fatalf("unable to add to retribution %v to store: %v",
				i, err)
		}
	}

	// Check that retribution store still has 2 entries.
	if count := countRetributions(t, frs); count != 2 {
		t.Fatalf("expected 2 retributions, found %v", count)
	}
}

// testRetributionStoreAdds adds all of the test retributions to the database,
// ensuring that the total number of elements increases by exactly 1 after each
// operation.  If the `failing` flag is provide, the test will restart the
// database and confirm that the delta is still 1.
func testRetributionStoreAdds(
	frs FailingRetributionStore,
	t *testing.T,
	failing bool) {

	// Iterate over retributions, adding each from the store. If we are
	// testing the store under failures, we restart the store and verify
	// that the contents are the same.
	for i, retInfo := range retributions {
		// Snapshot number of entries before and after the addition.
		nbefore := countRetributions(t, frs)
		if err := frs.Add(&retInfo); err != nil {
			t.Fatalf("unable to add to retribution %v to store: %v",
				i, err)
		}
		nafter := countRetributions(t, frs)

		// Check that only one retribution was added.
		if nafter-nbefore != 1 {
			t.Fatalf("expected %v retributions, found %v",
				nbefore+1, nafter)
		}

		if failing {
			frs.Restart()

			// Check that retribution store has persisted addition
			// after restarting.
			nrestart := countRetributions(t, frs)
			if nrestart-nbefore != 1 {
				t.Fatalf("expected %v retributions, found %v",
					nbefore+1, nrestart)
			}
		}
	}
}

// testRetributionStoreRemoves removes all of the test retributions to the
// database, ensuring that the total number of elements decreases by exactly 1
// after each operation.  If the `failing` flag is provide, the test will
// restart the database and confirm that the delta is the same.
func testRetributionStoreRemoves(
	frs FailingRetributionStore,
	t *testing.T,
	failing bool) {

	// Iterate over retributions, removing each from the store. If we are
	// testing the store under failures, we restart the store and verify
	// that the contents are the same.
	for i, retInfo := range retributions {
		// Snapshot number of entries before and after the removal.
		nbefore := countRetributions(t, frs)
		err := frs.Remove(&retInfo.chanPoint)
		switch {
		case nbefore == 0 && err == nil:

		case nbefore > 0 && err != nil:
			t.Fatalf("unable to remove to retribution %v "+
				"from store: %v", i, err)
		}
		nafter := countRetributions(t, frs)

		// If the store is empty, increment nbefore to simulate the
		// removal of one element.
		if nbefore == 0 {
			nbefore++
		}

		// Check that only one retribution was removed.
		if nbefore-nafter != 1 {
			t.Fatalf("expected %v retributions, found %v",
				nbefore-1, nafter)
		}

		if failing {
			frs.Restart()

			// Check that retribution store has persisted removal
			// after restarting.
			nrestart := countRetributions(t, frs)
			if nbefore-nrestart != 1 {
				t.Fatalf("expected %v retributions, found %v",
					nbefore-1, nrestart)
			}
		}
	}
}

// testRetributionStoreForAll iterates over the current entries in the
// retribution store, ensuring that each entry in the database is unique, and
// corresponds to exactly one of the entries in the test vector. If the
// `failing` flag is provide, the test will restart the database and confirm
// that the entries again validate against the test vectors.
func testRetributionStoreForAll(
	frs FailingRetributionStore,
	t *testing.T,
	failing bool) {

	// nrets is the number of retributions in the test vector
	nrets := len(retributions)

	// isRestart indicates whether or not the database has been restarted.
	// When testing for failures, this allows the test case to make a second
	// attempt without causing a subsequent restart on the second pass.
	var isRestart bool

restartCheck:
	// Construct a set of all channel points presented by the store. Entries
	// are only be added to the set if their corresponding retribution
	// information matches the test vector.
	var foundSet map[wire.OutPoint]struct{}

	// Iterate through the stored retributions, checking to see if we have
	// an equivalent retribution in the test vector. This will return an
	// error unless all persisted retributions exist in the test vector.
	if err := frs.ForAll(func(ret *retributionInfo) error {
		// Fetch the retribution information from the test vector. If
		// the entry does not exist, the test returns an error.
		if exRetInfo, ok := retributionMap[ret.chanPoint]; ok {
			// Compare the presented retribution information with
			// the expected value, fail if they are inconsistent.
			if !reflect.DeepEqual(ret, &exRetInfo) {
				return fmt.Errorf("unexpected retribution "+
					"retrieved from db --\n"+
					"want: %#v\ngot: %#v", exRetInfo, ret,
				)
			}

			// Retribution information from database matches the
			// test vector, record the channel point in the found
			// map.
			foundSet[ret.chanPoint] = struct{}{}

		} else {
			return fmt.Errorf("unknown retribution retrieved "+
				"from db: %v", ret)
		}

		return nil
	}, func() {
		foundSet = make(map[wire.OutPoint]struct{})
	}); err != nil {
		t.Fatalf("failed to iterate over persistent retributions: %v",
			err)
	}

	// Check that retribution store emits nrets entries
	if count := countRetributions(t, frs); count != nrets {
		t.Fatalf("expected %v retributions, found %v", nrets, count)
	}

	// Confirm that all of the retributions emitted from the iteration
	// correspond to unique channel points.
	nunique := len(foundSet)
	if nunique != nrets {
		t.Fatalf("expected %v unique retributions, only found %v",
			nrets, nunique)
	}

	// If in failure mode on only on first pass, restart the database and
	// rexecute the test.
	if failing && !isRestart {
		frs.Restart()
		isRestart = true

		goto restartCheck
	}
}

func initBreachedState(t *testing.T) (*BreachArbitrator,
	*lnwallet.LightningChannel, *lnwallet.LightningChannel,
	*lnwallet.LocalForceCloseSummary, chan *ContractBreachEvent) {

	// Create a pair of channels using a notifier that allows us to signal
	// a spend of the funding transaction. Alice's channel will be the on
	// observing a breach.
	alice, bob, err := createInitChannels(t)
	require.NoError(t, err, "unable to create test channels")

	// Instantiate a breach arbiter to handle the breach of alice's channel.
	contractBreaches := make(chan *ContractBreachEvent)

	brar, err := createTestArbiter(
		t, contractBreaches,
		testChannelStateDB(t, alice.State()).GetParentDB(),
	)
	require.NoError(t, err, "unable to initialize test breach arbiter")

	// Send one HTLC to Bob and perform a state transition to lock it in.
	htlcAmount := lnwire.NewMSatFromSatoshis(20000)
	htlc, _ := createHTLC(0, htlcAmount)
	if _, err := alice.AddHTLC(htlc, nil); err != nil {
		t.Fatalf("alice unable to add htlc: %v", err)
	}
	if _, err := bob.ReceiveHTLC(htlc); err != nil {
		t.Fatalf("bob unable to recv add htlc: %v", err)
	}
	if err := lnwallet.ForceStateTransition(alice, bob); err != nil {
		t.Fatalf("Can't update the channel state: %v", err)
	}

	// Generate the force close summary at this point in time, this will
	// serve as the old state bob will broadcast.
	bobClose, err := bob.ForceClose()
	require.NoError(t, err, "unable to force close bob's channel")

	// Now send another HTLC and perform a state transition, this ensures
	// Alice is ahead of the state Bob will broadcast.
	htlc2, _ := createHTLC(1, htlcAmount)
	if _, err := alice.AddHTLC(htlc2, nil); err != nil {
		t.Fatalf("alice unable to add htlc: %v", err)
	}
	if _, err := bob.ReceiveHTLC(htlc2); err != nil {
		t.Fatalf("bob unable to recv add htlc: %v", err)
	}
	if err := lnwallet.ForceStateTransition(alice, bob); err != nil {
		t.Fatalf("Can't update the channel state: %v", err)
	}

	return brar, alice, bob, bobClose, contractBreaches
}

// TestBreachHandoffSuccess tests that a channel's close observer properly
// delivers retribution information to the breach arbiter in response to a
// breach close. This test verifies correctness in the event that the handoff
// experiences no interruptions.
func TestBreachHandoffSuccess(t *testing.T) {
	brar, alice, _, bobClose, contractBreaches := initBreachedState(t)

	chanPoint := alice.ChannelPoint()

	// Signal a spend of the funding transaction and wait for the close
	// observer to exit.
	processACK := make(chan error)
	breach := &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: &lnwallet.BreachRetribution{
			BreachTxHash: bobClose.CloseTx.TxHash(),
			LocalOutputSignDesc: &input.SignDescriptor{
				Output: &wire.TxOut{
					PkScript: breachKeys[0],
				},
			},
		},
	}
	contractBreaches <- breach

	// We'll also wait to consume the ACK back from the breach arbiter.
	select {
	case err := <-processACK:
		if err != nil {
			t.Fatalf("handoff failed: %v", err)
		}
	case <-time.After(time.Second * 15):
		t.Fatalf("breach arbiter didn't send ack back")
	}

	// After exiting, the breach arbiter should have persisted the
	// retribution information and the channel should be shown as pending
	// force closed.
	assertArbiterBreach(t, brar, &chanPoint)

	// Send another breach event. Since the handoff for this channel was
	// already ACKed, the breach arbiter should immediately ACK and ignore
	// this event.
	breach = &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: &lnwallet.BreachRetribution{
			BreachTxHash: bobClose.CloseTx.TxHash(),
			LocalOutputSignDesc: &input.SignDescriptor{
				Output: &wire.TxOut{
					PkScript: breachKeys[0],
				},
			},
		},
	}

	contractBreaches <- breach

	// We'll also wait to consume the ACK back from the breach arbiter.
	select {
	case err := <-processACK:
		if err != nil {
			t.Fatalf("handoff failed: %v", err)
		}
	case <-time.After(time.Second * 15):
		t.Fatalf("breach arbiter didn't send ack back")
	}

	// State should not have changed.
	assertArbiterBreach(t, brar, &chanPoint)
}

// TestBreachHandoffFail tests that a channel's close observer properly
// delivers retribution information to the breach arbiter in response to a
// breach close. This test verifies correctness in the event that the breach
// arbiter fails to write the information to disk, and that a subsequent attempt
// at the handoff succeeds.
func TestBreachHandoffFail(t *testing.T) {
	brar, alice, _, bobClose, contractBreaches := initBreachedState(t)

	// Before alerting Alice of the breach, instruct our failing retribution
	// store to fail the next database operation, which we expect to write
	// the information handed off by the channel's close observer.
	fstore := brar.cfg.Store.(*failingRetributionStore)
	fstore.FailNextAdd(nil)

	// Signal the notifier to dispatch spend notifications of the funding
	// transaction using the transaction from bob's closing summary.
	chanPoint := alice.ChannelPoint()
	processACK := make(chan error)
	breach := &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: &lnwallet.BreachRetribution{
			BreachTxHash: bobClose.CloseTx.TxHash(),
			LocalOutputSignDesc: &input.SignDescriptor{
				Output: &wire.TxOut{
					PkScript: breachKeys[0],
				},
			},
		},
	}
	contractBreaches <- breach

	// We'll also wait to consume the ACK back from the breach arbiter.
	select {
	case err := <-processACK:
		if err == nil {
			t.Fatalf("breach write should have failed")
		}
	case <-time.After(time.Second * 15):
		t.Fatalf("breach arbiter didn't send ack back")
	}

	// Since the handoff failed, the breach arbiter should not show the
	// channel as breached, and the channel should also not have been marked
	// pending closed.
	assertNoArbiterBreach(t, brar, &chanPoint)
	assertNotPendingClosed(t, alice)

	brar, err := createTestArbiter(
		t, contractBreaches,
		testChannelStateDB(t, alice.State()).GetParentDB(),
	)
	require.NoError(t, err, "unable to initialize test breach arbiter")

	// Signal a spend of the funding transaction and wait for the close
	// observer to exit. This time we are allowing the handoff to succeed.
	breach = &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: &lnwallet.BreachRetribution{
			BreachTxHash: bobClose.CloseTx.TxHash(),
			LocalOutputSignDesc: &input.SignDescriptor{
				Output: &wire.TxOut{
					PkScript: breachKeys[0],
				},
			},
		},
	}

	contractBreaches <- breach

	select {
	case err := <-processACK:
		if err != nil {
			t.Fatalf("handoff failed: %v", err)
		}
	case <-time.After(time.Second * 15):
		t.Fatalf("breach arbiter didn't send ack back")
	}

	// Check that the breach was properly recorded in the breach arbiter,
	// and that the close observer marked the channel as pending closed
	// before exiting.
	assertArbiterBreach(t, brar, &chanPoint)
}

// testLeaseBreachOutput constructs a canonical lease-locked to_remote output.
func testLeaseBreachOutput(t *testing.T, expiry uint32,
	outpoint wire.OutPoint) breachedOutput {

	t.Helper()

	priv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	key := priv.PubKey()
	script, err := input.LeaseCommitScriptToRemoteConfirmed(key, expiry)
	require.NoError(t, err)

	scriptHash := sha256.Sum256(script)
	pkScript, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).
		AddData(scriptHash[:]).Script()
	require.NoError(t, err)

	desc := breachedOutputs[0].signDesc
	desc.KeyDesc.PubKey = key
	desc.DoubleTweak = nil
	desc.SingleTweak = nil
	desc.WitnessScript = script
	desc.Output = &wire.TxOut{
		Value:    1_000_000,
		PkScript: pkScript,
	}

	return makeBreachedOutput(
		&outpoint, input.CommitmentToRemoteConfirmed, nil, &desc, 1,
		fn.None[tlv.Blob](),
	)
}

// testConfirmedBreachOutput constructs an immediately final to_remote output.
func testConfirmedBreachOutput(t *testing.T,
	outpoint wire.OutPoint) breachedOutput {

	t.Helper()

	priv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	key := priv.PubKey()
	script, err := input.CommitScriptToRemoteConfirmed(key)
	require.NoError(t, err)

	scriptHash := sha256.Sum256(script)
	pkScript, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).
		AddData(scriptHash[:]).Script()
	require.NoError(t, err)

	desc := breachedOutputs[0].signDesc
	desc.KeyDesc.PubKey = key
	desc.DoubleTweak = nil
	desc.SingleTweak = nil
	desc.WitnessScript = script
	desc.Output = &wire.TxOut{
		Value:    1_000_000,
		PkScript: pkScript,
	}

	return makeBreachedOutput(
		&outpoint, input.CommitmentToRemoteConfirmed, nil, &desc, 1,
		fn.None[tlv.Blob](),
	)
}

// TestLeaseBreachOutputs verifies canonical lease recognition, legacy record
// decode upgrade, RequiredLockTime/BlocksToMaturity invariants, and direct
// script verification for a mature single-input lease sweep transaction.
func TestLeaseBreachOutputs(t *testing.T) {
	t.Parallel()

	// Arrange Alice's key and test canonical vs non-canonical lease scripts
	// across boundary CLTV expiries.
	priv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	key := priv.PubKey()

	for _, expiry := range []uint32{1, 16, 17, 500_000, ^uint32(0)} {
		script, err := input.LeaseCommitScriptToRemoteConfirmed(
			key, expiry,
		)
		require.NoError(t, err)

		got, ok := leaseOutputExpiry(script)
		require.True(t, ok)
		require.Equal(t, expiry, got)
	}

	ordinary, err := input.CommitScriptToRemoteConfirmed(key)
	require.NoError(t, err)
	_, ok := leaseOutputExpiry(ordinary)
	require.False(t, ok)

	leaseScript, err := input.LeaseCommitScriptToRemoteConfirmed(
		key, 500_000,
	)
	require.NoError(t, err)
	_, ok = leaseOutputExpiry(append(leaseScript, txscript.OP_TRUE))
	require.False(t, ok)

	// Construct a lease breachedOutput and verify it upgrades from
	// CommitmentToRemoteConfirmed to LeaseCommitmentToRemoteConfirmed with
	// RequiredLockTime and 1-block CSV maturity.
	const expiry = 500_000
	lease := testLeaseBreachOutput(t, expiry, breachOutPoints[0])
	require.Equal(
		t, input.LeaseCommitmentToRemoteConfirmed, lease.witnessType,
	)
	lockTime, ok := lease.RequiredLockTime()
	require.True(t, ok)
	require.EqualValues(t, expiry, lockTime)
	require.EqualValues(t, 1, lease.BlocksToMaturity())

	// Simulate a persisted record written by an older node before lease
	// witness type upgrade; decoding must restore LeaseCommitmentToRemote.
	lease.witnessType = input.CommitmentToRemoteConfirmed
	var encoded bytes.Buffer
	require.NoError(t, lease.Encode(&encoded))

	var restored breachedOutput
	require.NoError(t, restored.Decode(&encoded))
	require.Equal(
		t, input.LeaseCommitmentToRemoteConfirmed, restored.witnessType,
	)
	lockTime, ok = restored.RequiredLockTime()
	require.True(t, ok)
	require.EqualValues(t, expiry, lockTime)
	require.EqualValues(t, 1, restored.BlocksToMaturity())

	// Build a single-input sweep transaction locked at expiry with CSV
	// sequence 1, sign it with restored.CraftInputScript, and execute the
	// script engine to verify the witness satisfies the lease output.
	tx := wire.NewMsgTx(2)
	tx.LockTime = expiry
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: restored.OutPoint(),
		Sequence:         restored.BlocksToMaturity(),
	})
	tx.AddTxOut(&wire.TxOut{
		Value:    restored.signDesc.Output.Value - 1_000,
		PkScript: restored.signDesc.Output.PkScript,
	})

	fetcher := txscript.NewCannedPrevOutputFetcher(
		restored.signDesc.Output.PkScript,
		restored.signDesc.Output.Value,
	)
	hashes := txscript.NewTxSigHashes(tx, fetcher)
	signer := input.NewMockSigner([]*btcec.PrivateKey{priv}, nil)

	inputScript, err := restored.CraftInputScript(
		signer, tx, hashes, fetcher, 0,
	)
	require.NoError(t, err)
	tx.TxIn[0].Witness = inputScript.Witness

	engine, err := txscript.NewEngine(
		restored.signDesc.Output.PkScript, tx, 0,
		txscript.StandardVerifyFlags, nil, hashes,
		restored.signDesc.Output.Value, fetcher,
	)
	require.NoError(t, err)
	require.NoError(t, engine.Execute())
}

type spendTxs struct {
	commitSpendTx    *wire.MsgTx
	htlc2ndLevlTx    *wire.MsgTx
	htlc2ndLevlSpend *wire.MsgTx
	htlcSweep        *wire.MsgTx
}

// getSpendTransactions constructs unsigned spend transactions for the
// commitment and HTLC outputs of a breach retribution fixture.
func getSpendTransactions(signer input.Signer, chanPoint *wire.OutPoint,
	retribution *lnwallet.BreachRetribution) (*spendTxs, error) {

	localOutpoint := retribution.LocalOutpoint
	remoteOutpoint := retribution.RemoteOutpoint
	htlcOutpoint := retribution.HtlcRetributions[0].OutPoint

	// commitSpendTx is used to spend commitment outputs.
	commitSpendTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{
				PreviousOutPoint: localOutpoint,
			},
			{
				PreviousOutPoint: remoteOutpoint,
			},
		},
		TxOut: []*wire.TxOut{
			{Value: 500000000},
		},
	}

	// htlc2ndLevlTx is used to transition an htlc output on the commitment
	// transaction to a second level htlc.
	htlc2ndLevlTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{
				PreviousOutPoint: htlcOutpoint,
			},
		},
		TxOut: []*wire.TxOut{
			{Value: 20000},
		},
	}

	secondLvlOp := wire.OutPoint{
		Hash:  htlc2ndLevlTx.TxHash(),
		Index: 0,
	}

	// htlcSpendTx is used to spend from a second level htlc.
	htlcSpendTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{
				PreviousOutPoint: secondLvlOp,
			},
		},

		TxOut: []*wire.TxOut{
			{Value: 10000},
		},
	}

	// htlcSweep is used to spend the HTLC output directly using the
	// revocation key.
	htlcSweep := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{
				PreviousOutPoint: htlcOutpoint,
			},
		},
		TxOut: []*wire.TxOut{
			{Value: 21000},
		},
	}

	// In order for  the BreachArbitrator to detect that it is being spent
	// using the revocation key, it will inspect the witness. Therefore
	// sign and add the witness to the HTLC sweep.
	retInfo := newRetributionInfo(chanPoint, retribution)

	hashCache := input.NewTxSigHashesV0Only(htlcSweep)
	for i := range retInfo.breachedOutputs {
		inp := &retInfo.breachedOutputs[i]

		// Find the HTLC output. so we can add the witness.
		switch inp.witnessType {
		case input.HtlcAcceptedRevoke:
			fallthrough
		case input.HtlcOfferedRevoke:
			cannedFetcher := txscript.NewCannedPrevOutputFetcher(
				nil, 0,
			)
			inputScript, err := inp.CraftInputScript(
				signer, htlcSweep, hashCache, cannedFetcher, 0,
			)
			if err != nil {
				return nil, err
			}

			htlcSweep.TxIn[0].Witness = inputScript.Witness
		}
	}

	return &spendTxs{
		commitSpendTx:    commitSpendTx,
		htlc2ndLevlTx:    htlc2ndLevlTx,
		htlc2ndLevlSpend: htlcSpendTx,
		htlcSweep:        htlcSweep,
	}, nil
}

// mockBreachSweeper is a testify-backed UtxoSweeper mock for breach tests.
type mockBreachSweeper struct {
	testifymock.Mock
}

// newMockBreachSweeper creates a mockBreachSweeper whose expectations are
// automatically asserted when t finishes.
func newMockBreachSweeper(t *testing.T) *mockBreachSweeper {
	t.Helper()

	m := &mockBreachSweeper{}
	t.Cleanup(func() {
		m.AssertExpectations(t)
	})

	return m
}

// SweepInput records the offered input and sweep parameters via testify.
func (m *mockBreachSweeper) SweepInput(inp input.Input,
	params sweep.Params) (chan sweep.Result, error) {

	args := m.Called(inp, params)
	res, _ := args.Get(0).(chan sweep.Result)

	return res, args.Error(1)
}

// RelayFeePerKW records a relay fee query via testify.
func (m *mockBreachSweeper) RelayFeePerKW() chainfee.SatPerKWeight {
	args := m.Called()
	rate, _ := args.Get(0).(chainfee.SatPerKWeight)

	return rate
}

// PublishPreSignedTx records a pre-signed tx publication via testify.
func (m *mockBreachSweeper) PublishPreSignedTx(
	req sweep.PreSignedTxRequest) (<-chan sweep.Result, error) {

	args := m.Called(req)
	res, _ := args.Get(0).(<-chan sweep.Result)

	return res, args.Error(1)
}

// UpdateParams records a sweep parameter update via testify.
func (m *mockBreachSweeper) UpdateParams(op wire.OutPoint,
	params sweep.Params) (chan sweep.Result, error) {

	args := m.Called(op, params)
	res, _ := args.Get(0).(chan sweep.Result)

	return res, args.Error(1)
}

var _ UtxoSweeper = (*mockBreachSweeper)(nil)

// mockBreachClosedChannelStore is a testify-backed ClosedChannelStore mock for
// testing breach cleanup failures and retries.
type mockBreachClosedChannelStore struct {
	testifymock.Mock
}

// newMockBreachClosedChannelStore constructs a ClosedChannelStore mock with
// automatic expectation verification at teardown.
func newMockBreachClosedChannelStore(
	t *testing.T) *mockBreachClosedChannelStore {

	t.Helper()

	m := &mockBreachClosedChannelStore{}
	t.Cleanup(func() {
		m.AssertExpectations(t)
	})

	return m
}

// FetchClosedChannels delegates to testify mock expectations.
func (m *mockBreachClosedChannelStore) FetchClosedChannels(
	pendingOnly bool) ([]*chanstate.ChannelCloseSummary, error) {

	args := m.Called(pendingOnly)
	chans, _ := args.Get(0).([]*chanstate.ChannelCloseSummary)

	return chans, args.Error(1)
}

// FetchClosedChannel delegates to testify mock expectations.
func (m *mockBreachClosedChannelStore) FetchClosedChannel(
	chanID *wire.OutPoint) (*chanstate.ChannelCloseSummary, error) {

	args := m.Called(chanID)
	summary, _ := args.Get(0).(*chanstate.ChannelCloseSummary)

	return summary, args.Error(1)
}

// FetchClosedChannelForID delegates to testify mock expectations.
func (m *mockBreachClosedChannelStore) FetchClosedChannelForID(
	cid lnwire.ChannelID) (*chanstate.ChannelCloseSummary, error) {

	args := m.Called(cid)
	summary, _ := args.Get(0).(*chanstate.ChannelCloseSummary)

	return summary, args.Error(1)
}

// MarkChanFullyClosed delegates to testify mock expectations.
func (m *mockBreachClosedChannelStore) MarkChanFullyClosed(
	chanPoint *wire.OutPoint) error {

	args := m.Called(chanPoint)

	return args.Error(0)
}

// CloseChannel delegates to testify mock expectations.
func (m *mockBreachClosedChannelStore) CloseChannel(
	channel *chanstate.OpenChannel, summary *chanstate.ChannelCloseSummary,
	statuses ...chanstate.ChannelStatus) error {

	args := m.Called(channel, summary, statuses)

	return args.Error(0)
}

// AbandonChannel delegates to testify mock expectations.
func (m *mockBreachClosedChannelStore) AbandonChannel(
	chanPoint *wire.OutPoint, bestHeight uint32) error {

	args := m.Called(chanPoint, bestHeight)

	return args.Error(0)
}

var _ chanstate.ClosedChannelStore = (*mockBreachClosedChannelStore)(nil)

// breachSweepOffer captures the detached input and sweep parameters handed to
// UtxoSweeper.SweepInput during a test.
type breachSweepOffer struct {
	inp    input.Input
	params sweep.Params
}

// expectBreachOffer configures a single expected SweepInput call for outpoint,
// pushing the captured offer onto offers so the test can synchronize and
// inspect both the offered input copy and sweep parameters.
func expectBreachOffer(sweeper *mockBreachSweeper, op wire.OutPoint,
	offers chan<- breachSweepOffer) chan sweep.Result {

	resCh := make(chan sweep.Result, 1)
	sweeper.On(
		"SweepInput",
		testifymock.MatchedBy(func(inp input.Input) bool {
			return inp.OutPoint() == op
		}),
		testifymock.Anything,
	).Run(func(args testifymock.Arguments) {
		inp, _ := args.Get(0).(input.Input)
		params, _ := args.Get(1).(sweep.Params)
		offers <- breachSweepOffer{
			inp:    inp,
			params: params,
		}
	}).Return(resCh, nil).Once()

	return resCh
}

// waitBreachOffer waits up to defaultTimeout for the next captured offer.
func waitBreachOffer(t *testing.T,
	offers <-chan breachSweepOffer) breachSweepOffer {

	t.Helper()

	select {
	case offer := <-offers:
		return offer
	case <-time.After(defaultTimeout):
		require.FailNow(t, "timed out waiting for breach sweep offer")
		return breachSweepOffer{}
	}
}

// TestBreachOutputKindOf verifies that each breached witness type maps to the
// expected sweep policy kind, with unknown types defaulting conservatively to
// isolated revoked commitment handling.
func TestBreachOutputKindOf(t *testing.T) {
	t.Parallel()

	// Arrange witness types covering to_remote, revoked commitment,
	// first-level HTLC, second-level HTLC, and an unrecognized fallback.
	testCases := []struct {
		name        string
		witnessType input.StandardWitnessType
		expected    breachOutputKind
	}{
		{
			name:        "commitment_no_delay",
			witnessType: input.CommitmentNoDelay,
			expected:    breachToRemote,
		},
		{
			name:        "commitment_no_delay_tweakless",
			witnessType: input.CommitSpendNoDelayTweakless,
			expected:    breachToRemote,
		},
		{
			name:        "commitment_to_remote_confirmed",
			witnessType: input.CommitmentToRemoteConfirmed,
			expected:    breachToRemote,
		},
		{
			name:        "lease_commitment_to_remote_confirmed",
			witnessType: input.LeaseCommitmentToRemoteConfirmed,
			expected:    breachToRemote,
		},
		{
			name:        "taproot_remote_commit_spend",
			witnessType: input.TaprootRemoteCommitSpend,
			expected:    breachToRemote,
		},
		{
			name:        "taproot_remote_commit_spend_final",
			witnessType: input.TaprootRemoteCommitSpendFinal,
			expected:    breachToRemote,
		},
		{
			name:        "commitment_revoke",
			witnessType: input.CommitmentRevoke,
			expected:    breachRevokedCommit,
		},
		{
			name:        "taproot_commitment_revoke",
			witnessType: input.TaprootCommitmentRevoke,
			expected:    breachRevokedCommit,
		},
		{
			name:        "taproot_commitment_revoke_final",
			witnessType: input.TaprootCommitmentRevokeFinal,
			expected:    breachRevokedCommit,
		},
		{
			name:        "htlc_accepted_revoke",
			witnessType: input.HtlcAcceptedRevoke,
			expected:    breachFirstLevelHTLC,
		},
		{
			name:        "htlc_offered_revoke",
			witnessType: input.HtlcOfferedRevoke,
			expected:    breachFirstLevelHTLC,
		},
		{
			name:        "taproot_htlc_accepted_revoke",
			witnessType: input.TaprootHtlcAcceptedRevoke,
			expected:    breachFirstLevelHTLC,
		},
		{
			name:        "taproot_htlc_offered_revoke",
			witnessType: input.TaprootHtlcOfferedRevoke,
			expected:    breachFirstLevelHTLC,
		},
		{
			name:        "htlc_second_level_revoke",
			witnessType: input.HtlcSecondLevelRevoke,
			expected:    breachSecondLevelHTLC,
		},
		{
			name:        "taproot_htlc_second_level_revoke",
			witnessType: input.TaprootHtlcSecondLevelRevoke,
			expected:    breachSecondLevelHTLC,
		},
		{
			name:        "unknown_witness_fallback",
			witnessType: input.WitnessKeyHash,
			expected:    breachRevokedCommit,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Route the witness type through the breach sweep
			// policy classifier to verify to_remote sweeps stay
			// batchable while revoked outputs get isolated and
			// deadline-priced according to their race urgency.
			got := breachOutputKindOf(tc.witnessType)
			require.Equal(t, tc.expected, got)
		})
	}
}

// TestBreachSweepBudget verifies per-kind budget calculation including ToLocal
// reuse for to_remote, DeadlineHTLC ratio and cap for revoked outputs, and
// dust-floor clamping including zero budget for sub-dust outputs.
func TestBreachSweepBudget(t *testing.T) {
	t.Parallel()

	defaultCfg := *DefaultBudgetConfig()
	distinctRatioCfg := BudgetConfig{
		ToLocalRatio:      0.2,
		DeadlineHTLCRatio: 0.7,
	}

	// Arrange budget configurations and output values covering every policy
	// boundary. Using non-default, distinct ToLocalRatio and
	// DeadlineHTLCRatio values on the same config proves each output kind
	// honors its configured ratio field rather than falling back to
	// DefaultBudgetRatio or reading the other field.
	testCases := []struct {
		name     string
		cfg      BudgetConfig
		kind     breachOutputKind
		value    btcutil.Amount
		expected btcutil.Amount
	}{
		{
			name:     "to_remote_configured_ratio",
			cfg:      distinctRatioCfg,
			kind:     breachToRemote,
			value:    100_000,
			expected: 20_000,
		},
		{
			name: "to_remote_capped_by_to_local",
			cfg: BudgetConfig{
				ToLocalRatio: 0.5,
				ToLocal:      12_000,
			},
			kind:     breachToRemote,
			value:    100_000,
			expected: 12_000,
		},
		{
			name:     "revoked_commit_configured_ratio",
			cfg:      distinctRatioCfg,
			kind:     breachRevokedCommit,
			value:    100_000,
			expected: 70_000,
		},
		{
			name: "revoked_commit_capped_by_deadline_htlc",
			cfg: BudgetConfig{
				DeadlineHTLCRatio: 0.5,
				DeadlineHTLC:      20_000,
			},
			kind:     breachRevokedCommit,
			value:    100_000,
			expected: 20_000,
		},
		{
			name: "revoked_clamped_to_dust_floor",
			cfg: BudgetConfig{
				DeadlineHTLCRatio: 0.9,
			},
			kind:     breachFirstLevelHTLC,
			value:    500,
			expected: 500 - justiceDustLimit,
		},
		{
			name:     "revoked_at_dust_limit_zero_budget",
			cfg:      defaultCfg,
			kind:     breachSecondLevelHTLC,
			value:    justiceDustLimit,
			expected: 0,
		},
		{
			name:     "revoked_below_dust_limit_zero_budget",
			cfg:      defaultCfg,
			kind:     breachFirstLevelHTLC,
			value:    justiceDustLimit - 1,
			expected: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Calculate the sweeper fee budget to verify revoked
			// claims stay within DeadlineHTLC while never burning
			// below justiceDustLimit and to_remote reuses ToLocal.
			got := breachSweepBudget(tc.cfg, tc.kind, tc.value)
			require.Equal(t, tc.expected, got)
		})
	}
}

// TestBreachSweepDeadline verifies deadline calculation across normal CSV
// delays, short delays, legacy zero-delay fallback, and int32 overflow
// clamping.
func TestBreachSweepDeadline(t *testing.T) {
	t.Parallel()

	// Arrange confirmation heights and CSV delays exercising each deadline
	// boundary.
	testCases := []struct {
		name        string
		confHeight  uint32
		remoteDelay uint32
		expected    int32
	}{
		{
			name:        "normal_csv_delay",
			confHeight:  100,
			remoteDelay: 144,
			expected:    243,
		},
		{
			name:        "short_delay_equal_to_margin",
			confHeight:  100,
			remoteDelay: 1,
			expected:    100,
		},
		{
			name:        "legacy_zero_delay_fallback",
			confHeight:  100,
			remoteDelay: 0,
			expected: 100 + legacyRemoteDelay -
				justiceDeadlineMargin,
		},
		{
			name:        "overflow_above_max_int32_clamped",
			confHeight:  math.MaxInt32 - 5,
			remoteDelay: 20,
			expected:    math.MaxInt32,
		},
		{
			name:        "max_uint32_conf_height_clamped",
			confHeight:  math.MaxUint32,
			remoteDelay: 10,
			expected:    math.MaxInt32,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Derive the target confirmation height so revoked
			// claims finish before the peer's CSV spend matures,
			// legacy zero-delay records fall back cleanly, and
			// uint32 inputs never overflow int32 sweep deadlines.
			got := breachSweepDeadline(
				tc.confHeight, tc.remoteDelay,
			)
			require.Equal(t, tc.expected, got)
		})
	}

	// Verify a legacy retribution record with remoteDelay == 0 flows
	// through breachSweepSession directly to breachSweepDeadline without a
	// second normalization path.
	legacyArb := NewBreachArbitrator(&BreachConfig{
		Budget: *DefaultBudgetConfig(),
	})
	legacyOut := newTestJusticeOutput(t, 1, input.CommitmentRevoke, 50_000)
	legacyOut.confHeight = 100
	legacySession := newBreachSweepSession(
		legacyArb, &retributionInfo{remoteDelay: 0}, 100,
	)
	legacyParams := legacySession.buildSweepParams(&legacyOut)
	require.Equal(
		t,
		fn.Some(breachSweepDeadline(100, 0)),
		legacyParams.DeadlineHeight,
	)
}

// TestBreachRetryDelay verifies that hard-deadline claims retry every block
// while soft or no-deadline claims use bounded 1/2/4/8/16-block backoff.
func TestBreachRetryDelay(t *testing.T) {
	t.Parallel()

	// Arrange attempt counts for both hard-deadline and non-hard-deadline
	// claims.
	testCases := []struct {
		name         string
		hardDeadline bool
		attempt      uint32
		expected     uint32
	}{
		{
			name:         "hard_deadline_attempt_1",
			hardDeadline: true,
			attempt:      1,
			expected:     1,
		},
		{
			name:         "hard_deadline_attempt_5",
			hardDeadline: true,
			attempt:      5,
			expected:     1,
		},
		{
			name:         "soft_deadline_attempt_1",
			hardDeadline: false,
			attempt:      1,
			expected:     1,
		},
		{
			name:         "soft_deadline_attempt_2",
			hardDeadline: false,
			attempt:      2,
			expected:     2,
		},
		{
			name:         "soft_deadline_attempt_3",
			hardDeadline: false,
			attempt:      3,
			expected:     4,
		},
		{
			name:         "soft_deadline_attempt_4",
			hardDeadline: false,
			attempt:      4,
			expected:     8,
		},
		{
			name:         "soft_deadline_attempt_5",
			hardDeadline: false,
			attempt:      5,
			expected:     16,
		},
		{
			name:         "soft_deadline_attempt_10_capped",
			hardDeadline: false,
			attempt:      10,
			expected:     16,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Verify hard-deadline claims re-offer on every block
			// while soft/no-deadline claims back off exponentially
			// up to maxBreachRetryBackoff without starving sweeps.
			got := breachRetryDelay(tc.hardDeadline, tc.attempt)
			require.Equal(t, tc.expected, got)
		})
	}
}

// TestBreachedOutputDetachedCopy verifies that detachedCopy deep-copies all
// mutable slices, Output, and resolutionBlob while preserving nil optional
// slices and clearing transient signing state.
func TestBreachedOutputDetachedCopy(t *testing.T) {
	t.Parallel()

	// Arrange a populated breachedOutput with every slice and option set.
	populated := breachedOutput{
		amt:         50_000,
		outpoint:    breachOutPoints[0],
		witnessType: input.TaprootHtlcOfferedRevoke,
		confHeight:  777,
		signDesc: input.SignDescriptor{
			SingleTweak:   []byte{1, 2, 3},
			TapTweak:      []byte{4, 5, 6},
			WitnessScript: []byte{7, 8, 9},
			ControlBlock:  []byte{10, 11, 12},
			Output: &wire.TxOut{
				Value:    50_000,
				PkScript: []byte{0x51, 0x20, 0xaa},
			},
			SigHashes: &txscript.TxSigHashes{},
			PrevOutputFetcher: txscript.NewCannedPrevOutputFetcher(
				[]byte{0x51}, 50_000,
			),
		},
		secondLevelWitnessScript: []byte{13, 14, 15},
		secondLevelTapTweak:      [32]byte{99},
		witnessFunc: func(_ *wire.MsgTx, _ *txscript.TxSigHashes,
			_ int) (*input.Script, error) {

			return &input.Script{}, nil
		},
		resolutionBlob: fn.Some(tlv.Blob{21, 22, 23}),
	}

	// Copy populated, then mutate every backing slice and field on the
	// original to confirm zero aliasing.
	copied := populated.detachedCopy()

	populated.signDesc.SingleTweak[0] ^= 0xff
	populated.signDesc.TapTweak[0] ^= 0xff
	populated.signDesc.WitnessScript[0] ^= 0xff
	populated.signDesc.ControlBlock[0] ^= 0xff
	populated.signDesc.Output.Value = 1
	populated.signDesc.Output.PkScript[0] ^= 0xff
	populated.secondLevelWitnessScript[0] ^= 0xff
	populated.secondLevelTapTweak[0] ^= 0xff
	populated.resolutionBlob.UnsafeFromSome()[0] ^= 0xff

	// Assert the detached copy retained all original values and cleared
	// transient signing caches.
	require.Equal(t, uint32(777), copied.confHeight)
	require.Equal(t, []byte{1, 2, 3}, copied.signDesc.SingleTweak)
	require.Equal(t, []byte{4, 5, 6}, copied.signDesc.TapTweak)
	require.Equal(t, []byte{7, 8, 9}, copied.signDesc.WitnessScript)
	require.Equal(t, []byte{10, 11, 12}, copied.signDesc.ControlBlock)
	require.NotSame(t, populated.signDesc.Output, copied.signDesc.Output)
	require.EqualValues(t, 50_000, copied.signDesc.Output.Value)
	require.Equal(
		t, []byte{0x51, 0x20, 0xaa}, copied.signDesc.Output.PkScript,
	)
	require.Nil(t, copied.signDesc.SigHashes)
	require.Nil(t, copied.signDesc.PrevOutputFetcher)
	require.Nil(t, copied.witnessFunc)
	require.Equal(
		t, []byte{13, 14, 15}, copied.secondLevelWitnessScript,
	)
	require.Equal(t, [32]byte{99}, copied.secondLevelTapTweak)
	require.Equal(
		t, tlv.Blob{21, 22, 23}, copied.resolutionBlob.UnsafeFromSome(),
	)

	// Arrange a valid breachedOutput whose optional byte slices and
	// resolutionBlob are nil/None and verify detachedCopy preserves nil.
	minimal := breachedOutput{
		amt:         10_000,
		outpoint:    breachOutPoints[1],
		witnessType: input.CommitmentNoDelay,
		confHeight:  200,
		signDesc: input.SignDescriptor{
			Output: &wire.TxOut{
				Value:    10_000,
				PkScript: []byte{0x00, 0x14},
			},
		},
		resolutionBlob: fn.None[tlv.Blob](),
	}

	minimalCopy := minimal.detachedCopy()
	require.Nil(t, minimalCopy.signDesc.SingleTweak)
	require.Nil(t, minimalCopy.signDesc.TapTweak)
	require.Nil(t, minimalCopy.signDesc.WitnessScript)
	require.Nil(t, minimalCopy.signDesc.ControlBlock)
	require.Nil(t, minimalCopy.secondLevelWitnessScript)
	require.True(t, minimalCopy.resolutionBlob.IsNone())
	require.NotSame(t, minimal.signDesc.Output, minimalCopy.signDesc.Output)
	require.EqualValues(t, 10_000, minimalCopy.signDesc.Output.Value)
}

// TestBreachSweepSessionOffers verifies that sweepRetribution anchors every
// root breachedOutput to breachConfHeight and offers to_remote, revoked
// to_local, and first-level HTLC outputs with the expected isolation, budget,
// deadline, immediate flag, and detached confHeight.
func TestBreachSweepSessionOffers(t *testing.T) {
	t.Parallel()

	const (
		hintHeight       = uint32(100)
		breachConfHeight = uint32(105)
		tipHeight        = uint32(200)
		remoteDelay      = uint32(20)
		leaseExpiry      = uint32(500_000)
	)

	// Arrange an arbiter with a testify mock sweeper and a breach carrying
	// one to_remote, one lease-locked to_remote, one revoked to_local, and
	// one first-level HTLC output. The current chain tip is ahead of
	// breachConfHeight to simulate a restart after confirmation.
	sweeper := newMockBreachSweeper(t)
	notifier := mock.MakeMockSpendNotifier()
	cfg := *DefaultBudgetConfig()
	brar := NewBreachArbitrator(&BreachConfig{
		CloseLink: func(_ *wire.OutPoint, _ ChannelCloseType) {},
		Notifier:  notifier,
		Sweeper:   sweeper,
		Budget:    cfg,
	})
	t.Cleanup(func() {
		require.NoError(t, brar.Stop())
	})

	toRemote := testConfirmedBreachOutput(t, breachOutPoints[0])
	leaseRemote := testLeaseBreachOutput(t, leaseExpiry, breachOutPoints[1])
	toLocal := newTestJusticeOutput(
		t, 1, input.CommitmentRevoke, 200_000,
	)
	htlc := newTestJusticeOutput(
		t, 2, input.HtlcOfferedRevoke, 50_000,
	)
	breachInfo := &retributionInfo{
		chanPoint:    breachOutPoints[0],
		breachHeight: hintHeight,
		remoteDelay:  remoteDelay,
		breachedOutputs: []breachedOutput{
			toRemote,
			leaseRemote,
			toLocal,
			htlc,
		},
	}

	offers := make(chan breachSweepOffer, 4)
	expectBreachOffer(sweeper, toRemote.outpoint, offers)
	expectBreachOffer(sweeper, leaseRemote.outpoint, offers)
	expectBreachOffer(sweeper, toLocal.outpoint, offers)
	expectBreachOffer(sweeper, htlc.outpoint, offers)

	// Launch sweepRetribution, confirm the breach at breachConfHeight, and
	// deliver the initial current-tip epoch that RegisterBlockEpochNtfn
	// dispatches on registration.
	confEv := &chainntnfs.ConfirmationEvent{
		Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
	}
	confEv.Confirmed <- &chainntnfs.TxConfirmation{
		BlockHeight: breachConfHeight,
	}
	brar.wg.Add(1)
	go brar.sweepRetribution(confEv, breachInfo)
	notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: int32(tipHeight)}

	// Collect all four offers keyed by outpoint.
	byOp := make(map[wire.OutPoint]breachSweepOffer, 4)
	for range 4 {
		offer := waitBreachOffer(t, offers)
		byOp[offer.inp.OutPoint()] = offer
	}

	// Assert to_remote is offered as a normal batchable sweep with ToLocal
	// budget, no deadline, Immediate=false, and anchored confHeight.
	remoteOffer := byOp[toRemote.outpoint]
	require.False(t, remoteOffer.params.NoInputBatch)
	require.False(t, remoteOffer.params.Immediate)
	require.True(t, remoteOffer.params.DeadlineHeight.IsNone())
	require.Equal(
		t, breachSweepBudget(cfg, breachToRemote, toRemote.Amount()),
		remoteOffer.params.Budget,
	)
	require.Equal(t, breachConfHeight, remoteOffer.inp.HeightHint())

	// Assert lease-locked to_remote is also classified as a normal
	// to_remote sweep while preserving its absolute RequiredLockTime on the
	// detached copy handed to UtxoSweeper.
	leaseOffer := byOp[leaseRemote.outpoint]
	require.False(t, leaseOffer.params.NoInputBatch)
	require.False(t, leaseOffer.params.Immediate)
	require.True(t, leaseOffer.params.DeadlineHeight.IsNone())
	require.Equal(
		t, breachSweepBudget(cfg, breachToRemote, leaseRemote.Amount()),
		leaseOffer.params.Budget,
	)
	require.Equal(t, breachConfHeight, leaseOffer.inp.HeightHint())
	lockTime, hasLockTime := leaseOffer.inp.RequiredLockTime()
	require.True(t, hasLockTime)
	require.Equal(t, leaseExpiry, lockTime)

	// Assert revoked to_local is isolated with Immediate=true, hard
	// deadline anchored to breachConfHeight, and capped DeadlineHTLC
	// budget.
	expectedHardDeadline := breachSweepDeadline(
		breachConfHeight, remoteDelay,
	)
	localOffer := byOp[toLocal.outpoint]
	require.True(t, localOffer.params.NoInputBatch)
	require.True(t, localOffer.params.Immediate)
	require.Equal(
		t, fn.Some(expectedHardDeadline),
		localOffer.params.DeadlineHeight,
	)
	require.Equal(
		t,
		breachSweepBudget(cfg, breachRevokedCommit, toLocal.Amount()),
		localOffer.params.Budget,
	)
	require.Equal(t, breachConfHeight, localOffer.inp.HeightHint())

	// Assert first-level HTLC is isolated with Immediate=false, soft
	// deadline anchored to tipHeight rather than the historical
	// breachConfHeight, while retaining breachConfHeight as its height
	// hint for spend scanning.
	expectedSoftDeadline := breachSweepDeadline(tipHeight, remoteDelay)
	htlcOffer := byOp[htlc.outpoint]
	require.True(t, htlcOffer.params.NoInputBatch)
	require.False(t, htlcOffer.params.Immediate)
	require.Equal(
		t, fn.Some(expectedSoftDeadline),
		htlcOffer.params.DeadlineHeight,
	)
	require.Equal(
		t, breachSweepBudget(cfg, breachFirstLevelHTLC, htlc.Amount()),
		htlcOffer.params.Budget,
	)
	require.Equal(t, breachConfHeight, htlcOffer.inp.HeightHint())

	// Stop the arbiter before inspecting breachInfo.breachedOutputs so the
	// spend watch has exited, and verify root confHeight was updated on
	// every original entry as well.
	require.NoError(t, brar.Stop())
	for i := range breachInfo.breachedOutputs {
		require.Equal(
			t, breachConfHeight,
			breachInfo.breachedOutputs[i].confHeight,
		)
	}
}

// TestBreachSweepSessionSecondLevel verifies that a second-level HTLC spend
// processed after the session tip has moved past SpendingHeight immediately
// offers the converted child claim with its hard deadline anchored to
// SpendingHeight (not the current tip), and that a late result arriving on the
// original parent offer channel is discarded without disrupting the child.
func TestBreachSweepSessionSecondLevel(t *testing.T) {
	t.Parallel()

	const (
		confHeight       = uint32(100)
		spendingHeight   = int32(105)
		processingHeight = int32(112)
		remoteDelay      = uint32(12)
	)

	// Arrange a breach session with a single first-level Taproot HTLC.
	sweeper := newMockBreachSweeper(t)
	cfg := *DefaultBudgetConfig()
	brar := NewBreachArbitrator(&BreachConfig{
		Sweeper: sweeper,
		Budget:  cfg,
	})
	t.Cleanup(func() {
		require.NoError(t, brar.Stop())
	})

	htlc := newTestJusticeOutput(
		t, 1, input.TaprootHtlcOfferedRevoke, 80_000,
	)
	htlc.confHeight = confHeight
	parentOp := htlc.outpoint

	breachInfo := &retributionInfo{
		chanPoint:       breachOutPoints[0],
		breachHeight:    confHeight,
		remoteDelay:     remoteDelay,
		breachedOutputs: []breachedOutput{htlc},
	}

	secondLevelTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: parentOp,
			Witness:          wire.TxWitness{{1}, {2}, {3}},
		}},
		TxOut: []*wire.TxOut{{
			Value:    75_000,
			PkScript: bytes.Clone(htlc.signDesc.Output.PkScript),
		}},
	}
	childOp := wire.OutPoint{
		Hash:  secondLevelTx.TxHash(),
		Index: 0,
	}

	offers := make(chan breachSweepOffer, 2)
	parentResCh := expectBreachOffer(sweeper, parentOp, offers)
	expectBreachOffer(sweeper, childOp, offers)

	session := newBreachSweepSession(brar, breachInfo, confHeight)
	sessionDone := make(chan struct{})
	t.Cleanup(func() {
		close(sessionDone)
		session.resultWG.Wait()
	})

	// Offer the parent first-level HTLC, advance the session tip past
	// spendingHeight, and then process the peer's historical second-level
	// spend from spendingHeight.
	session.offerPending(sessionDone)
	parentOffer := waitBreachOffer(t, offers)
	require.False(t, parentOffer.params.Immediate)
	require.False(t, session.handleBlock(processingHeight, sessionDone))

	done := session.handleSpends([]spend{{
		index: 0,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        secondLevelTx,
			SpenderInputIndex: 0,
			SpendingHeight:    spendingHeight,
		},
	}}, sessionDone)
	require.False(t, done)

	// Assert the converted child is immediately offered with its hard
	// deadline anchored to spendingHeight (105) rather than
	// processingHeight (112).
	childOffer := waitBreachOffer(t, offers)
	require.True(t, childOffer.params.NoInputBatch)
	require.True(t, childOffer.params.Immediate)
	require.Equal(
		t, fn.Some(breachSweepDeadline(
			uint32(spendingHeight), remoteDelay,
		)),
		childOffer.params.DeadlineHeight,
	)
	require.Equal(t, uint32(spendingHeight), childOffer.inp.HeightHint())
	require.Equal(
		t, input.TaprootHtlcSecondLevelRevoke,
		childOffer.inp.WitnessType(),
	)

	// Deliver a late terminal error on the original parent offer channel
	// (such as a spend-registration failure forwarded by UtxoSweeper) and
	// feed it through handleSweepResult; it must be discarded by
	// missing-outpoint lookup and leave the child claim live in offered
	// state.
	parentResCh <- sweep.Result{
		Err: errors.New("wait for spend: notifier unavailable"),
	}
	select {
	case lateRes := <-session.sweepResults:
		require.Equal(t, parentOp, lateRes.outpoint)
		session.handleSweepResult(lateRes)
	case <-time.After(defaultTimeout):
		require.FailNow(t, "timed out waiting for late parent result")
	}

	require.NotContains(t, session.claims, parentOp)
	require.Equal(t, breachClaimOffered, session.claims[childOp].state)

	// Advancing blocks must not re-offer the live child claim.
	require.False(t, session.handleBlock(processingHeight+1, sessionDone))
}

// TestBreachSweepSessionRetries verifies that hard-deadline claims retry on the
// next block after a result-channel error, non-hard-deadline claims apply
// backoff across blocks, and the breach remains unresolved while non-spend
// errors persist.
func TestBreachSweepSessionRetries(t *testing.T) {
	t.Parallel()

	const (
		confHeight  = uint32(100)
		remoteDelay = uint32(20)
	)

	// Arrange a breach with one hard-deadline revoked commit output and one
	// non-hard-deadline to_remote output.
	sweeper := newMockBreachSweeper(t)
	brar := NewBreachArbitrator(&BreachConfig{
		Sweeper: sweeper,
		Budget:  *DefaultBudgetConfig(),
	})
	t.Cleanup(func() {
		require.NoError(t, brar.Stop())
	})

	revoked := newTestJusticeOutput(
		t, 1, input.CommitmentRevoke, 100_000,
	)
	revoked.confHeight = confHeight
	toRemote := testConfirmedBreachOutput(t, breachOutPoints[0])
	toRemote.confHeight = confHeight

	breachInfo := &retributionInfo{
		chanPoint:       breachOutPoints[0],
		breachHeight:    confHeight,
		remoteDelay:     remoteDelay,
		breachedOutputs: []breachedOutput{revoked, toRemote},
	}

	// Expect initial offers for both outputs, then 2 consecutive next-block
	// retries for revoked (at 101 and 102) and backoff retries for
	// to_remote (attempt 1 fails at 100 -> retries at 101; attempt 2 fails
	// at 101 -> skips 102 and retries at 103).
	offers := make(chan breachSweepOffer, 6)
	revokedRes1 := expectBreachOffer(sweeper, revoked.outpoint, offers)
	remoteRes1 := expectBreachOffer(sweeper, toRemote.outpoint, offers)
	revokedRes2 := expectBreachOffer(sweeper, revoked.outpoint, offers)
	remoteRes2 := expectBreachOffer(sweeper, toRemote.outpoint, offers)
	expectBreachOffer(sweeper, revoked.outpoint, offers)
	expectBreachOffer(sweeper, toRemote.outpoint, offers)

	session := newBreachSweepSession(brar, breachInfo, confHeight)
	sessionDone := make(chan struct{})
	t.Cleanup(func() {
		close(sessionDone)
		session.resultWG.Wait()
	})

	drainResult := func() {
		t.Helper()
		select {
		case res := <-session.sweepResults:
			session.handleSweepResult(res)
		case <-time.After(defaultTimeout):
			require.FailNow(t, "timed out waiting for sweep result")
		}
	}

	// Perform initial offers at height 100 and fail both with a terminal
	// sweeper error (such as spend-registration failure forwarded via
	// markInputFatal).
	terminalErr := errors.New("wait for spend: notifier unavailable")
	session.offerPending(sessionDone)
	waitBreachOffer(t, offers)
	waitBreachOffer(t, offers)

	revokedRes1 <- sweep.Result{Err: terminalErr}
	drainResult()
	remoteRes1 <- sweep.Result{Err: terminalErr}
	drainResult()

	// At height 101 both claims retry (attempt 1 delay is 1 block for
	// both); fail both again.
	require.False(t, session.handleBlock(101, sessionDone))
	waitBreachOffer(t, offers)
	waitBreachOffer(t, offers)

	revokedRes2 <- sweep.Result{Err: terminalErr}
	drainResult()
	remoteRes2 <- sweep.Result{Err: terminalErr}
	drainResult()

	// At height 102 only the hard-deadline revoked output retries;
	// to_remote backs off by 2 blocks until height 103.
	require.False(t, session.handleBlock(102, sessionDone))
	retryAt102 := waitBreachOffer(t, offers)
	require.Equal(t, revoked.outpoint, retryAt102.inp.OutPoint())
	require.Empty(t, offers)

	// At height 103 to_remote becomes eligible again while the breach
	// remains unresolved with both outputs still present.
	require.False(t, session.handleBlock(103, sessionDone))
	retryAt103 := waitBreachOffer(t, offers)
	require.Equal(t, toRemote.outpoint, retryAt103.inp.OutPoint())
	require.Len(t, breachInfo.breachedOutputs, 2)
}

// TestBreachSweepSessionSweeperShutdown verifies that a synchronous
// sweep.ErrSweeperShuttingDown immediately halts further offers in the current
// pass and across subsequent blocks.
func TestBreachSweepSessionSweeperShutdown(t *testing.T) {
	t.Parallel()

	// Arrange two pending outputs where the first SweepInput call returns
	// sweep.ErrSweeperShuttingDown; the second output must never be
	// offered.
	sweeper := newMockBreachSweeper(t)
	brar := NewBreachArbitrator(&BreachConfig{
		Sweeper: sweeper,
		Budget:  *DefaultBudgetConfig(),
	})
	t.Cleanup(func() {
		require.NoError(t, brar.Stop())
	})

	first := newTestJusticeOutput(t, 1, input.CommitmentRevoke, 100_000)
	second := testConfirmedBreachOutput(t, breachOutPoints[0])
	breachInfo := &retributionInfo{
		chanPoint:       breachOutPoints[0],
		breachHeight:    100,
		remoteDelay:     10,
		breachedOutputs: []breachedOutput{first, second},
	}

	sweeper.On(
		"SweepInput",
		testifymock.MatchedBy(func(inp input.Input) bool {
			return inp.OutPoint() == first.outpoint
		}),
		testifymock.Anything,
	).Return((chan sweep.Result)(nil), sweep.ErrSweeperShuttingDown).Once()

	session := newBreachSweepSession(brar, breachInfo, 100)
	sessionDone := make(chan struct{})
	t.Cleanup(func() {
		close(sessionDone)
		session.resultWG.Wait()
	})

	// Offer pending outputs and advance a block; sweeper.AssertExpectations
	// proves SweepInput was never called a second time.
	session.offerPending(sessionDone)
	require.True(t, session.sweeperDown)
	require.False(t, session.handleBlock(101, sessionDone))
}

// TestBreachSweepSessionCleanupRetry verifies that a transient cleanupBreach
// error keeps the breach persisted, retries MarkChanFullyClosed on the next
// block, and removes the retribution record only after cleanup succeeds.
func TestBreachSweepSessionCleanupRetry(t *testing.T) {
	t.Parallel()

	// Arrange a breach store, a testify mock ClosedChannelStore that fails
	// the first MarkChanFullyClosed call and succeeds on the second, and a
	// completion subscriber.
	store := newMockRetributionStore()
	closedDB := newMockBreachClosedChannelStore(t)
	sweeper := newMockBreachSweeper(t)

	chanPoint := breachOutPoints[0]
	revoked := newTestJusticeOutput(t, 1, input.CommitmentRevoke, 100_000)
	revoked.confHeight = 100
	breachInfo := &retributionInfo{
		chanPoint:       chanPoint,
		breachHeight:    100,
		remoteDelay:     10,
		breachedOutputs: []breachedOutput{revoked},
	}
	require.NoError(t, store.Add(breachInfo))

	closedDB.On("MarkChanFullyClosed", &chanPoint).Return(
		errors.New("transient db error"),
	).Once()
	closedDB.On("MarkChanFullyClosed", &chanPoint).Return(nil).Once()

	brar := NewBreachArbitrator(&BreachConfig{
		DB:      closedDB,
		Store:   store,
		Sweeper: sweeper,
		Budget:  *DefaultBudgetConfig(),
	})
	t.Cleanup(func() {
		require.NoError(t, brar.Stop())
	})

	completeChan := make(chan struct{})
	alreadyDone, err := brar.SubscribeBreachComplete(
		&chanPoint, completeChan,
	)
	require.NoError(t, err)
	require.False(t, alreadyDone)

	session := newBreachSweepSession(brar, breachInfo, 100)
	sessionDone := make(chan struct{})
	t.Cleanup(func() {
		close(sessionDone)
		session.resultWG.Wait()
	})

	// Spend the sole breached output; the first cleanup fails so the
	// retribution record stays in the store and completeChan stays open.
	done := session.handleSpends([]spend{{
		index: 0,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        &wire.MsgTx{TxIn: []*wire.TxIn{{}}},
			SpenderInputIndex: 0,
		},
	}}, sessionDone)
	require.False(t, done)

	isBreached, err := store.IsBreached(&chanPoint)
	require.NoError(t, err)
	require.True(t, isBreached)

	select {
	case <-completeChan:
		require.FailNow(t, "breach completed before cleanup succeeded")
	default:
	}

	// On the next block epoch, cleanup retries and succeeds, removing the
	// store record and closing completeChan.
	require.True(t, session.handleBlock(101, sessionDone))

	isBreached, err = store.IsBreached(&chanPoint)
	require.NoError(t, err)
	require.False(t, isBreached)

	select {
	case <-completeChan:
	case <-time.After(defaultTimeout):
		require.FailNow(t, "timed out waiting for breach completion")
	}
}

// TestBreachSweepSessionSpendRegistrationFailure verifies that a transient
// RegisterSpendNtfn error on one output does not stall or discard spends on
// already-registered outputs, retries only the missing registration on the
// next block epoch, and cleans up once all spends arrive.
func TestBreachSweepSessionSpendRegistrationFailure(t *testing.T) {
	t.Parallel()

	// Arrange an arbiter with two breached outputs: the first output's
	// RegisterSpendNtfn succeeds with an already-buffered spend event,
	// while the second output fails registration both initially and on the
	// post-spend watch pass before succeeding on the next-block retry.
	store := newMockRetributionStore()
	closedDB := newMockBreachClosedChannelStore(t)
	sweeper := newMockBreachSweeper(t)
	notifier := &chainntnfs.MockChainNotifier{}
	t.Cleanup(func() {
		notifier.AssertExpectations(t)
	})

	epochChan := make(chan *chainntnfs.BlockEpoch, 2)
	notifier.On("RegisterBlockEpochNtfn", (*chainntnfs.BlockEpoch)(nil)).
		Return(&chainntnfs.BlockEpochEvent{
			Epochs: epochChan,
			Cancel: func() {},
		}, nil).Once()

	chanPoint := breachOutPoints[0]
	alreadySpent := newTestJusticeOutput(
		t, 1, input.CommitmentRevoke, 100_000,
	)
	revoked := testConfirmedBreachOutput(t, breachOutPoints[1])
	breachInfo := &retributionInfo{
		chanPoint:       chanPoint,
		breachHeight:    100,
		remoteDelay:     10,
		breachedOutputs: []breachedOutput{alreadySpent, revoked},
	}
	require.NoError(t, store.Add(breachInfo))

	alreadySpentTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: alreadySpent.outpoint,
		}},
		TxOut: []*wire.TxOut{{Value: 90_000}},
	}
	alreadySpentHash := alreadySpentTx.TxHash()
	alreadySpentEv := chainntnfs.NewSpendEvent(func() {})
	alreadySpentEv.Spend <- &chainntnfs.SpendDetail{
		SpentOutPoint:  &alreadySpent.outpoint,
		SpenderTxHash:  &alreadySpentHash,
		SpendingTx:     alreadySpentTx,
		SpendingHeight: 100,
	}

	notifier.On(
		"RegisterSpendNtfn", &alreadySpent.outpoint,
		alreadySpent.signDesc.Output.PkScript, uint32(100),
	).Return(alreadySpentEv, nil).Once()

	regFailed := make(chan struct{}, 2)
	notifier.On(
		"RegisterSpendNtfn", &revoked.outpoint,
		revoked.signDesc.Output.PkScript, uint32(100),
	).Run(func(_ testifymock.Arguments) {
		regFailed <- struct{}{}
	}).Return((*chainntnfs.SpendEvent)(nil), errors.New("notifier busy")).
		Twice()

	revokedEv := chainntnfs.NewSpendEvent(func() {})
	regSucceeded := make(chan struct{}, 1)
	notifier.On(
		"RegisterSpendNtfn", &revoked.outpoint,
		revoked.signDesc.Output.PkScript, uint32(100),
	).Run(func(_ testifymock.Arguments) {
		regSucceeded <- struct{}{}
	}).Return(revokedEv, nil).Once()

	offers := make(chan breachSweepOffer, 2)
	expectBreachOffer(sweeper, alreadySpent.outpoint, offers)
	expectBreachOffer(sweeper, revoked.outpoint, offers)
	closedDB.On("MarkChanFullyClosed", &chanPoint).Return(nil).Once()

	brar := NewBreachArbitrator(&BreachConfig{
		CloseLink: func(_ *wire.OutPoint, _ ChannelCloseType) {},
		DB:        closedDB,
		Store:     store,
		Notifier:  notifier,
		Sweeper:   sweeper,
		Budget:    *DefaultBudgetConfig(),
	})
	t.Cleanup(func() {
		require.NoError(t, brar.Stop())
	})

	completeChan := make(chan struct{})
	alreadyDone, err := brar.SubscribeBreachComplete(
		&chanPoint, completeChan,
	)
	require.NoError(t, err)
	require.False(t, alreadyDone)

	// Confirm the breach and send the initial current-tip epoch; the
	// healthy alreadySpent output must still consume and reconcile its
	// spend immediately even while revoked's registration is failing.
	confEv := &chainntnfs.ConfirmationEvent{
		Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
	}
	confEv.Confirmed <- &chainntnfs.TxConfirmation{BlockHeight: 100}
	brar.wg.Add(1)
	go brar.sweepRetribution(confEv, breachInfo)
	epochChan <- &chainntnfs.BlockEpoch{Height: 100}

	for range 2 {
		waitBreachOffer(t, offers)
	}

	// Both the initial watch pass and the post-spend watch pass (after
	// alreadySpent is removed) attempt to register revoked and fail,
	// proving alreadySpent progressed without waiting for a block retry.
	for range 2 {
		select {
		case <-regFailed:
		case <-time.After(defaultTimeout):
			require.FailNow(
				t, "timed out waiting for spend reg failure",
			)
		}
	}

	require.Empty(t, alreadySpentEv.Spend)
	isBreached, err := store.IsBreached(&chanPoint)
	require.NoError(t, err)
	require.True(t, isBreached)

	// Advance one block so retryMissing re-attempts only revoked's missing
	// registration, then deliver revoked's spend so cleanup completes.
	epochChan <- &chainntnfs.BlockEpoch{Height: 101}
	select {
	case <-regSucceeded:
	case <-time.After(defaultTimeout):
		require.FailNow(t, "timed out waiting for spend reg retry")
	}

	revokedTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: revoked.outpoint,
		}},
		TxOut: []*wire.TxOut{{Value: 90_000}},
	}
	revokedHash := revokedTx.TxHash()
	revokedEv.Spend <- &chainntnfs.SpendDetail{
		SpentOutPoint:  &revoked.outpoint,
		SpenderTxHash:  &revokedHash,
		SpendingTx:     revokedTx,
		SpendingHeight: 102,
	}

	select {
	case <-completeChan:
	case <-time.After(defaultTimeout):
		require.FailNow(t, "timed out waiting for breach resolution")
	}
}

// breachSpendFixture holds a confirmed breach arbiter test fixture prepared for
// spend-delivery assertions.
type breachSpendFixture struct {
	brar      *BreachArbitrator
	alice     *lnwallet.LightningChannel
	chanPoint wire.OutPoint
	notifier  *mock.SpendNotifier
	offers    chan breachSweepOffer
	spendTxs  *spendTxs
	localOp   wire.OutPoint
	remoteOp  wire.OutPoint
	htlcOp    wire.OutPoint
}

// setupBreachSpendFixture creates a breached channel, registers sweeper
// expectations for the initial commitment outputs plus any extraOutpoints,
// hands off the breach, and confirms it.
func setupBreachSpendFixture(t *testing.T,
	extraOutpoints ...func(*spendTxs) wire.OutPoint) *breachSpendFixture {

	t.Helper()

	brar, alice, _, bobClose, contractBreaches := initBreachedState(t)

	height := bobClose.ChanSnapshot.CommitHeight
	forceCloseTx := bobClose.CloseTx
	chanPoint := alice.ChannelPoint()

	retribution, err := lnwallet.NewBreachRetribution(
		alice.State(), height, 1, forceCloseTx,
		fn.Some[lnwallet.AuxLeafStore](&lnwallet.MockAuxLeafStore{}),
		fn.Some[lnwallet.AuxContractResolver](
			&lnwallet.MockAuxContractResolver{},
		),
		fn.None[lnwallet.AuxSigner](),
	)
	require.NoError(t, err, "unable to create breach retribution")

	aliceKeyPriv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	signer := input.NewMockSigner([]*btcec.PrivateKey{aliceKeyPriv}, nil)
	spendTxs, err := getSpendTransactions(signer, &chanPoint, retribution)
	require.NoError(t, err)

	localOp := retribution.LocalOutpoint
	remoteOp := retribution.RemoteOutpoint
	htlcOp := retribution.HtlcRetributions[0].OutPoint

	// Expect the three commitment outputs plus any follow-up outpoints.
	sweeper, ok := brar.cfg.Sweeper.(*mockBreachSweeper)
	require.True(t, ok)
	offers := make(chan breachSweepOffer, 3+len(extraOutpoints))
	expectBreachOffer(sweeper, localOp, offers)
	expectBreachOffer(sweeper, remoteOp, offers)
	expectBreachOffer(sweeper, htlcOp, offers)
	for _, extraOp := range extraOutpoints {
		expectBreachOffer(sweeper, extraOp(spendTxs), offers)
	}

	// Hand off the breach event and mark the channel pending-closed.
	processACK := make(chan error, 1)
	contractBreaches <- &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: retribution,
	}
	require.NoError(t, <-processACK)

	state := alice.State()
	require.NoError(t, state.CloseChannel(&channeldb.ChannelCloseSummary{
		ChanPoint:               state.FundingOutpoint,
		ChainHash:               state.ChainHash,
		RemotePub:               state.IdentityPub,
		CloseType:               channeldb.BreachClose,
		Capacity:                state.Capacity,
		IsPending:               true,
		ShortChanID:             state.ShortChanID(),
		RemoteCurrentRevocation: state.RemoteCurrentRevocation,
		RemoteNextRevocation:    state.RemoteNextRevocation,
		LocalChanConfig:         state.LocalChanCfg,
	}))
	assertArbiterBreach(t, brar, &chanPoint)
	assertPendingClosed(t, alice)

	// Confirm the breach transaction, deliver the initial current-tip
	// epoch, and wait for all three initial offers.
	notifier, ok := brar.cfg.Notifier.(*mock.SpendNotifier)
	require.True(t, ok)
	notifier.ConfChan <- &chainntnfs.TxConfirmation{BlockHeight: 10}
	notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: 10}
	for range 3 {
		waitBreachOffer(t, offers)
	}

	return &breachSpendFixture{
		brar:      brar,
		alice:     alice,
		chanPoint: chanPoint,
		notifier:  notifier,
		offers:    offers,
		spendTxs:  spendTxs,
		localOp:   localOp,
		remoteOp:  remoteOp,
		htlcOp:    htlcOp,
	}
}

// TestBreachSpends checks that BreachArbitrator offers all breached outputs to
// UtxoSweeper, handles direct HTLC revocation spends as well as second-level
// HTLC transitions, and cleans up the channel once all outputs are spent.
func TestBreachSpends(t *testing.T) {
	t.Run("direct_htlc_revocation_spend", func(t *testing.T) {
		// Arrange a confirmed breach with three initial sweeper offers.
		f := setupBreachSpendFixture(t)

		// Deliver confirmed commitment spends and a direct revocation
		// spend of the HTLC output.
		f.notifier.Spend(&f.localOp, 11, f.spendTxs.commitSpendTx)
		f.notifier.Spend(&f.remoteOp, 11, f.spendTxs.commitSpendTx)
		f.notifier.Spend(&f.htlcOp, 11, f.spendTxs.htlcSweep)

		// Assert the channel is cleaned up without extra offers.
		assertBrarCleanup(
			t, f.brar, &f.chanPoint,
			testChannelStateDB(t, f.alice.State()),
		)
	})

	t.Run("second_level_htlc_conversion", func(t *testing.T) {
		// Arrange a confirmed breach expecting an immediate follow-up
		// offer for the second-level HTLC child outpoint.
		secondLevelOp := func(st *spendTxs) wire.OutPoint {
			return wire.OutPoint{
				Hash:  st.htlc2ndLevlTx.TxHash(),
				Index: 0,
			}
		}
		f := setupBreachSpendFixture(t, secondLevelOp)
		childOp := secondLevelOp(f.spendTxs)

		// Deliver commitment spends and the peer's second-level HTLC
		// spend, then verify the child is offered immediately before
		// delivering its spend.
		f.notifier.Spend(&f.localOp, 11, f.spendTxs.commitSpendTx)
		f.notifier.Spend(&f.remoteOp, 11, f.spendTxs.commitSpendTx)
		f.notifier.Spend(&f.htlcOp, 11, f.spendTxs.htlc2ndLevlTx)

		childOffer := waitBreachOffer(t, f.offers)
		require.Equal(t, childOp, childOffer.inp.OutPoint())
		require.True(t, childOffer.params.Immediate)
		require.True(t, childOffer.params.NoInputBatch)

		f.notifier.Spend(&childOp, 12, f.spendTxs.htlc2ndLevlSpend)

		// Assert the channel is fully resolved after the child spends.
		assertBrarCleanup(
			t, f.brar, &f.chanPoint,
			testChannelStateDB(t, f.alice.State()),
		)
	})
}

// TestBreachJusticeRestart verifies that a restarted BreachArbitrator loads
// persisted retributions on startup, re-offers all outputs to UtxoSweeper once
// the breach confirms, and completes cleanup after the outputs spend.
func TestBreachJusticeRestart(t *testing.T) {
	brar, alice, _, bobClose, contractBreaches := initBreachedState(t)
	channelDB := testChannelStateDB(t, alice.State()).GetParentDB()

	height := bobClose.ChanSnapshot.CommitHeight
	forceCloseTx := bobClose.CloseTx
	chanPoint := alice.ChannelPoint()

	retribution, err := lnwallet.NewBreachRetribution(
		alice.State(), height, 1, forceCloseTx,
		fn.Some[lnwallet.AuxLeafStore](&lnwallet.MockAuxLeafStore{}),
		fn.Some[lnwallet.AuxContractResolver](
			&lnwallet.MockAuxContractResolver{},
		),
		fn.None[lnwallet.AuxSigner](),
	)
	require.NoError(t, err)

	// Persist the breach and mark the channel pending-closed, then stop
	// the original arbiter before the breach confirms.
	processACK := make(chan error, 1)
	contractBreaches <- &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: retribution,
	}
	require.NoError(t, <-processACK)

	state := alice.State()
	require.NoError(t, state.CloseChannel(&channeldb.ChannelCloseSummary{
		ChanPoint:               state.FundingOutpoint,
		ChainHash:               state.ChainHash,
		RemotePub:               state.IdentityPub,
		CloseType:               channeldb.BreachClose,
		Capacity:                state.Capacity,
		IsPending:               true,
		ShortChanID:             state.ShortChanID(),
		RemoteCurrentRevocation: state.RemoteCurrentRevocation,
		RemoteNextRevocation:    state.RemoteNextRevocation,
		LocalChanConfig:         state.LocalChanCfg,
	}))
	require.NoError(t, brar.Stop())

	// Restart a fresh BreachArbitrator on the same DB and expect all three
	// persisted outputs to be offered once the breach confirms.
	restarted, err := createTestArbiter(
		t, make(chan *ContractBreachEvent), channelDB,
	)
	require.NoError(t, err)

	localOp := retribution.LocalOutpoint
	remoteOp := retribution.RemoteOutpoint
	htlcOp := retribution.HtlcRetributions[0].OutPoint

	sweeper, ok := restarted.cfg.Sweeper.(*mockBreachSweeper)
	require.True(t, ok)
	offers := make(chan breachSweepOffer, 3)
	expectBreachOffer(sweeper, localOp, offers)
	expectBreachOffer(sweeper, remoteOp, offers)
	expectBreachOffer(sweeper, htlcOp, offers)

	notifier, ok := restarted.cfg.Notifier.(*mock.SpendNotifier)
	require.True(t, ok)
	notifier.ConfChan <- &chainntnfs.TxConfirmation{BlockHeight: 20}
	notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: 20}
	for range 3 {
		waitBreachOffer(t, offers)
	}

	// Deliver spends for all three outputs and confirm full cleanup.
	aliceKeyPriv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	signer := input.NewMockSigner([]*btcec.PrivateKey{aliceKeyPriv}, nil)
	spendTxs, err := getSpendTransactions(signer, &chanPoint, retribution)
	require.NoError(t, err)

	notifier.Spend(&localOp, 21, spendTxs.commitSpendTx)
	notifier.Spend(&remoteOp, 21, spendTxs.commitSpendTx)
	notifier.Spend(&htlcOp, 21, spendTxs.htlcSweep)

	assertBrarCleanup(
		t, restarted, &chanPoint, testChannelStateDB(t, alice.State()),
	)
}

// assertArbiterBreach checks that the breach arbiter has persisted the breach
// information for a particular channel.
func assertArbiterBreach(t *testing.T, brar *BreachArbitrator,
	chanPoint *wire.OutPoint) {

	t.Helper()

	isBreached, err := brar.IsBreached(chanPoint)
	if err != nil {
		t.Fatalf("unable to determine if channel is "+
			"breached: %v", err)
	}

	if !isBreached {
		t.Fatalf("channel %v was never marked breached",
			chanPoint)
	}

}

// assertNoArbiterBreach checks that the breach arbiter has not persisted the
// breach information for a particular channel.
func assertNoArbiterBreach(t *testing.T, brar *BreachArbitrator,
	chanPoint *wire.OutPoint) {

	t.Helper()

	isBreached, err := brar.IsBreached(chanPoint)
	if err != nil {
		t.Fatalf("unable to determine if channel is "+
			"breached: %v", err)
	}

	if isBreached {
		t.Fatalf("channel %v was marked breached",
			chanPoint)
	}
}

// assertBrarCleanup blocks until the given channel point has been removed the
// retribution store and the channel is fully closed in the database.
func assertBrarCleanup(t *testing.T, brar *BreachArbitrator,
	chanPoint *wire.OutPoint, db *channeldb.ChannelStateDB) {

	t.Helper()

	err := wait.NoError(func() error {
		isBreached, err := brar.IsBreached(chanPoint)
		if err != nil {
			return err
		}

		if isBreached {
			return fmt.Errorf("channel %v still breached",
				chanPoint)
		}

		closedChans, err := db.FetchClosedChannels(false)
		if err != nil {
			return err
		}

		for _, channel := range closedChans {
			switch {
			// Wrong channel.
			case channel.ChanPoint != *chanPoint:
				continue

			// Right channel, fully closed!
			case !channel.IsPending:
				return nil
			}

			// Still pending.
			return fmt.Errorf("channel %v still pending "+
				"close", chanPoint)
		}

		return fmt.Errorf("channel %v not closed", chanPoint)

	}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
}

// assertPendingClosed checks that the channel has been marked pending closed in
// the channel database.
func assertPendingClosed(t *testing.T, c *lnwallet.LightningChannel) {
	t.Helper()

	closedChans, err := testChannelStateDB(
		t, c.State(),
	).FetchClosedChannels(true)
	require.NoError(t, err, "unable to load pending closed channels")

	for _, chanSummary := range closedChans {
		if chanSummary.ChanPoint == c.ChannelPoint() {
			return
		}
	}

	t.Fatalf("channel %v was not marked pending closed", c.ChannelPoint())
}

// assertNotPendingClosed checks that the channel has not been marked pending
// closed in the channel database.
func assertNotPendingClosed(t *testing.T, c *lnwallet.LightningChannel) {
	t.Helper()

	closedChans, err := testChannelStateDB(
		t, c.State(),
	).FetchClosedChannels(true)
	require.NoError(t, err, "unable to load pending closed channels")

	for _, chanSummary := range closedChans {
		if chanSummary.ChanPoint == c.ChannelPoint() {
			t.Fatalf("channel %v was marked pending closed",
				c.ChannelPoint())
		}
	}
}

// createTestArbiter instantiates a breach arbiter with a failing retribution
// store and a testify-backed mock sweeper whose expectations are verified at
// test teardown.
func createTestArbiter(t *testing.T, contractBreaches chan *ContractBreachEvent,
	db *channeldb.DB) (*BreachArbitrator, error) {

	// Create a failing retribution store, that wraps a normal one.
	store := newFailingRetributionStore(func() RetributionStorer {
		return NewRetributionStore(db)
	})

	sweeper := newMockBreachSweeper(t)
	notifier := mock.MakeMockSpendNotifier()
	ba := NewBreachArbitrator(&BreachConfig{
		CloseLink:        func(_ *wire.OutPoint, _ ChannelCloseType) {},
		DB:               db.ChannelStateDB(),
		ContractBreaches: contractBreaches,
		Notifier:         notifier,
		Store:            store,
		Sweeper:          sweeper,
		Budget:           *DefaultBudgetConfig(),
	})

	if err := ba.Start(); err != nil {
		return nil, err
	}
	t.Cleanup(func() {
		require.NoError(t, ba.Stop())
	})

	return ba, nil
}

// createInitChannels creates two initialized test channels funded with 10 BTC,
// with 5 BTC allocated to each side. Within the channel, Alice is the
// initiator.
func createInitChannels(t *testing.T) (
	*lnwallet.LightningChannel, *lnwallet.LightningChannel, error) {

	aliceKeyPriv, aliceKeyPub := btcec.PrivKeyFromBytes(
		channels.AlicesPrivKey,
	)
	bobKeyPriv, bobKeyPub := btcec.PrivKeyFromBytes(
		channels.BobsPrivKey,
	)

	channelCapacity, err := btcutil.NewAmount(10)
	if err != nil {
		return nil, nil, err
	}

	channelBal := channelCapacity / 2
	aliceDustLimit := btcutil.Amount(200)
	bobDustLimit := btcutil.Amount(1300)
	csvTimeoutAlice := uint32(5)
	csvTimeoutBob := uint32(4)

	prevOut := &wire.OutPoint{
		Hash:  channels.TestHdSeed,
		Index: 0,
	}
	fundingTxIn := wire.NewTxIn(prevOut, nil, nil)

	aliceCfg := channeldb.ChannelConfig{
		ChannelStateBounds: channeldb.ChannelStateBounds{
			MaxPendingAmount: lnwire.MilliSatoshi(rand.Int63()),
			ChanReserve:      0,
			MinHTLC:          0,
			MaxAcceptedHtlcs: uint16(rand.Int31()),
		},
		CommitmentParams: channeldb.CommitmentParams{
			DustLimit: aliceDustLimit,
			CsvDelay:  uint16(csvTimeoutAlice),
		},
		MultiSigKey: keychain.KeyDescriptor{
			PubKey: aliceKeyPub,
		},
		RevocationBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeyPub,
		},
		PaymentBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeyPub,
		},
		DelayBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeyPub,
		},
		HtlcBasePoint: keychain.KeyDescriptor{
			PubKey: aliceKeyPub,
		},
	}
	bobCfg := channeldb.ChannelConfig{
		ChannelStateBounds: channeldb.ChannelStateBounds{
			MaxPendingAmount: lnwire.MilliSatoshi(rand.Int63()),
			ChanReserve:      0,
			MinHTLC:          0,
			MaxAcceptedHtlcs: uint16(rand.Int31()),
		},
		CommitmentParams: channeldb.CommitmentParams{
			DustLimit: bobDustLimit,
			CsvDelay:  uint16(csvTimeoutBob),
		},
		MultiSigKey: keychain.KeyDescriptor{
			PubKey: bobKeyPub,
		},
		RevocationBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeyPub,
		},
		PaymentBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeyPub,
		},
		DelayBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeyPub,
		},
		HtlcBasePoint: keychain.KeyDescriptor{
			PubKey: bobKeyPub,
		},
	}

	bobRoot, err := chainhash.NewHash(bobKeyPriv.Serialize())
	if err != nil {
		return nil, nil, err
	}
	bobPreimageProducer := shachain.NewRevocationProducer(*bobRoot)
	bobFirstRevoke, err := bobPreimageProducer.AtIndex(0)
	if err != nil {
		return nil, nil, err
	}
	bobCommitPoint := input.ComputeCommitmentPoint(bobFirstRevoke[:])

	aliceRoot, err := chainhash.NewHash(aliceKeyPriv.Serialize())
	if err != nil {
		return nil, nil, err
	}
	alicePreimageProducer := shachain.NewRevocationProducer(*aliceRoot)
	aliceFirstRevoke, err := alicePreimageProducer.AtIndex(0)
	if err != nil {
		return nil, nil, err
	}
	aliceCommitPoint := input.ComputeCommitmentPoint(aliceFirstRevoke[:])

	aliceCommitTx, bobCommitTx, err := lnwallet.CreateCommitmentTxns(
		channelBal, channelBal, &aliceCfg, &bobCfg, aliceCommitPoint,
		bobCommitPoint, *fundingTxIn, channeldb.SingleFunderTweaklessBit,
		false, 0,
	)
	if err != nil {
		return nil, nil, err
	}

	dbAlice := channeldb.OpenForTesting(t, t.TempDir())
	dbBob := channeldb.OpenForTesting(t, t.TempDir())

	estimator := chainfee.NewStaticEstimator(12500, 0)
	feePerKw, err := estimator.EstimateFeePerKW(1)
	if err != nil {
		return nil, nil, err
	}

	commitFee := feePerKw.FeeForWeight(input.CommitWeight)

	// TODO(roasbeef): need to factor in commit fee?
	aliceCommit := channeldb.ChannelCommitment{
		CommitHeight:  0,
		LocalBalance:  lnwire.NewMSatFromSatoshis(channelBal - commitFee),
		RemoteBalance: lnwire.NewMSatFromSatoshis(channelBal),
		FeePerKw:      btcutil.Amount(feePerKw),
		CommitFee:     commitFee,
		CommitTx:      aliceCommitTx,
		CommitSig:     bytes.Repeat([]byte{1}, 71),
	}
	bobCommit := channeldb.ChannelCommitment{
		CommitHeight:  0,
		LocalBalance:  lnwire.NewMSatFromSatoshis(channelBal),
		RemoteBalance: lnwire.NewMSatFromSatoshis(channelBal - commitFee),
		FeePerKw:      btcutil.Amount(feePerKw),
		CommitFee:     commitFee,
		CommitTx:      bobCommitTx,
		CommitSig:     bytes.Repeat([]byte{1}, 71),
	}

	var chanIDBytes [8]byte
	if _, err := io.ReadFull(crand.Reader, chanIDBytes[:]); err != nil {
		return nil, nil, err
	}

	shortChanID := lnwire.NewShortChanIDFromInt(
		binary.BigEndian.Uint64(chanIDBytes[:]),
	)

	aliceChannelState := &chanstate.OpenChannel{
		LocalChanCfg:            aliceCfg,
		RemoteChanCfg:           bobCfg,
		IdentityPub:             aliceKeyPub,
		FundingOutpoint:         *prevOut,
		ShortChannelID:          shortChanID,
		ChanType:                channeldb.SingleFunderTweaklessBit,
		IsInitiator:             true,
		Capacity:                channelCapacity,
		RemoteCurrentRevocation: bobCommitPoint,
		RevocationProducer:      alicePreimageProducer,
		RevocationStore:         shachain.NewRevocationStore(),
		LocalCommitment:         aliceCommit,
		RemoteCommitment:        aliceCommit,
		Db:                      dbAlice.ChannelStateDB(),
		FundingTxn:              channels.TestFundingTx,
	}
	bobChannelState := &chanstate.OpenChannel{
		LocalChanCfg:            bobCfg,
		RemoteChanCfg:           aliceCfg,
		IdentityPub:             bobKeyPub,
		FundingOutpoint:         *prevOut,
		ShortChannelID:          shortChanID,
		ChanType:                channeldb.SingleFunderTweaklessBit,
		IsInitiator:             false,
		Capacity:                channelCapacity,
		RemoteCurrentRevocation: aliceCommitPoint,
		RevocationProducer:      bobPreimageProducer,
		RevocationStore:         shachain.NewRevocationStore(),
		LocalCommitment:         bobCommit,
		RemoteCommitment:        bobCommit,
		Db:                      dbBob.ChannelStateDB(),
	}

	aliceSigner := input.NewMockSigner(
		[]*btcec.PrivateKey{aliceKeyPriv}, nil,
	)
	bobSigner := input.NewMockSigner([]*btcec.PrivateKey{bobKeyPriv}, nil)

	signerMock := lnwallet.NewDefaultAuxSignerMock(t)
	alicePool := lnwallet.NewSigPool(1, aliceSigner)
	channelAlice, err := lnwallet.NewLightningChannel(
		aliceSigner, aliceChannelState, alicePool,
		lnwallet.WithLeafStore(&lnwallet.MockAuxLeafStore{}),
		lnwallet.WithAuxSigner(signerMock),
	)
	if err != nil {
		return nil, nil, err
	}
	alicePool.Start()
	t.Cleanup(func() {
		require.NoError(t, alicePool.Stop())
	})

	bobPool := lnwallet.NewSigPool(1, bobSigner)
	channelBob, err := lnwallet.NewLightningChannel(
		bobSigner, bobChannelState, bobPool,
		lnwallet.WithLeafStore(&lnwallet.MockAuxLeafStore{}),
		lnwallet.WithAuxSigner(signerMock),
	)
	if err != nil {
		return nil, nil, err
	}
	bobPool.Start()
	t.Cleanup(func() {
		require.NoError(t, bobPool.Stop())
	})

	addr := &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 18556,
	}
	if err := channelAlice.State().SyncPending(addr, 101); err != nil {
		return nil, nil, err
	}

	addr = &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 18555,
	}
	if err := channelBob.State().SyncPending(addr, 101); err != nil {
		return nil, nil, err
	}

	// Now that the channel are open, simulate the start of a session by
	// having Alice and Bob extend their revocation windows to each other.
	err = initRevocationWindows(channelAlice, channelBob)
	if err != nil {
		return nil, nil, err
	}

	return channelAlice, channelBob, nil
}

// initRevocationWindows simulates a new channel being opened within the p2p
// network by populating the initial revocation windows of the passed
// commitment state machines.
//
// TODO(conner) remove code duplication
func initRevocationWindows(chanA, chanB *lnwallet.LightningChannel) error {
	aliceNextRevoke, err := chanA.NextRevocationKey()
	if err != nil {
		return err
	}
	if err := chanB.InitNextRevocation(*aliceNextRevoke); err != nil {
		return err
	}

	bobNextRevoke, err := chanB.NextRevocationKey()
	if err != nil {
		return err
	}
	if err := chanA.InitNextRevocation(*bobNextRevoke); err != nil {
		return err
	}

	return nil
}

// createHTLC is a utility function for generating an HTLC with a given
// preimage and a given amount.
// TODO(conner) remove code duplication
func createHTLC(data int, amount lnwire.MilliSatoshi) (*lnwire.UpdateAddHTLC, [32]byte) {
	preimage := bytes.Repeat([]byte{byte(data)}, 32)
	paymentHash := sha256.Sum256(preimage)

	var returnPreimage [32]byte
	copy(returnPreimage[:], preimage)

	return &lnwire.UpdateAddHTLC{
		ID:          uint64(data),
		PaymentHash: paymentHash,
		Amount:      amount,
		Expiry:      uint32(5),
	}, returnPreimage
}

// testTaprootBreachSignDesc creates a minimal taproot sign descriptor for
// breach-arbitrator unit tests that only need a taproot output script.
func testTaprootBreachSignDesc(t *testing.T) *input.SignDescriptor {
	t.Helper()

	pkScript, err := input.PayToTaprootScript(&input.TaprootNUMSKey)
	require.NoError(t, err)

	return &input.SignDescriptor{
		Output: &wire.TxOut{
			Value:    1000,
			PkScript: pkScript,
		},
	}
}

// testBreachTxHash is the hash of the breach transaction whose outputs
// newTestJusticeOutput creates.
var testBreachTxHash = chainhash.Hash{1}

// newTestJusticeOutput creates a taproot breached output. Its tap tweaks and
// second-level witness script are derived from its index, so that every output
// of a breach has its own.
func newTestJusticeOutput(t *testing.T, index uint32,
	witnessType input.StandardWitnessType,
	value btcutil.Amount) breachedOutput {

	signDesc := testTaprootBreachSignDesc(t)
	signDesc.Output.Value = int64(value)
	signDesc.TapTweak = []byte{byte(index)}

	return breachedOutput{
		amt: value,
		outpoint: wire.OutPoint{
			Hash:  testBreachTxHash,
			Index: index,
		},
		witnessType:              witnessType,
		signDesc:                 *signDesc,
		secondLevelWitnessScript: []byte{byte(index)},
		secondLevelTapTweak:      [32]byte{byte(index)},
	}
}

// TestNewRetributionInfoTaprootFinalWitnessTypes verifies that final taproot
// breaches use the final witness enums for the settled commitment outputs and
// preserve their auxiliary resolution blobs.
func TestNewRetributionInfoTaprootFinalWitnessTypes(t *testing.T) {
	t.Parallel()

	// Arrange: Create a final taproot breach with both settled commitment
	// outputs present and auxiliary blobs attached.
	settledBlob := tlv.Blob("settled-blob")
	breachedBlob := tlv.Blob("breached-blob")
	chanType := channeldb.SimpleTaprootFeatureBit |
		channeldb.TaprootFinalBit

	breachInfo := &lnwallet.BreachRetribution{
		LocalOutpoint:        wire.OutPoint{Index: 1},
		RemoteOutpoint:       wire.OutPoint{Index: 2},
		LocalOutputSignDesc:  testTaprootBreachSignDesc(t),
		RemoteOutputSignDesc: testTaprootBreachSignDesc(t),
		ChanType:             chanType,
		LocalResolutionBlob:  fn.Some(settledBlob),
		RemoteResolutionBlob: fn.Some(breachedBlob),
	}

	// Act: Convert the wallet retribution into the breach-arbitrator form.
	retInfo := newRetributionInfo(&wire.OutPoint{}, breachInfo)

	// Assert: The final taproot witness enums, blobs, and CSV maturity are
	// preserved.
	require.Len(t, retInfo.breachedOutputs, 2)

	require.Equal(
		t, input.TaprootRemoteCommitSpendFinal,
		retInfo.breachedOutputs[0].witnessType,
	)
	require.Equal(
		t, uint32(1), retInfo.breachedOutputs[0].BlocksToMaturity(),
	)
	require.Equal(
		t, input.TaprootCommitmentRevokeFinal,
		retInfo.breachedOutputs[1].witnessType,
	)
	require.Equal(
		t, settledBlob,
		retInfo.breachedOutputs[0].resolutionBlob.UnsafeFromSome(),
	)
	require.Equal(
		t, breachedBlob,
		retInfo.breachedOutputs[1].resolutionBlob.UnsafeFromSome(),
	)
}

// TestNewRetributionInfoSkipsBlankHtlc verifies that a blank HTLC
// retribution is skipped, since its nil sign descriptor output cannot be
// used, and that the surviving outputs are the right ones.
func TestNewRetributionInfoSkipsBlankHtlc(t *testing.T) {
	t.Parallel()

	// Arrange: Create a breach carrying one blank and one populated HTLC
	// retribution.
	signDesc := testTaprootBreachSignDesc(t)
	breachInfo := &lnwallet.BreachRetribution{
		LocalOutpoint:       wire.OutPoint{Index: 1},
		LocalOutputSignDesc: signDesc,
		ChanType:            channeldb.SimpleTaprootFeatureBit,
		HtlcRetributions: []lnwallet.HtlcRetribution{
			{},
			{
				SignDesc: *signDesc,
				OutPoint: wire.OutPoint{Index: 3},
			},
		},
	}

	// Act: Convert the wallet retribution into the breach-arbitrator form.
	// The blank entry must be skipped rather than dereferenced here.
	retInfo := newRetributionInfo(&wire.OutPoint{}, breachInfo)

	// Assert: Only the local output and the populated HTLC are swept, so
	// the blank entry was skipped and the populated one survived.
	require.Len(t, retInfo.breachedOutputs, 2)
	require.EqualValues(t, 1, retInfo.breachedOutputs[0].outpoint.Index)
	require.EqualValues(t, 3, retInfo.breachedOutputs[1].outpoint.Index)
}

// TestTaprootBriefcaseRoundTripFinalWitnessTypes verifies that final taproot
// breach outputs survive taproot briefcase encoding and decoding with their
// control blocks and auxiliary blobs intact.
func TestTaprootBriefcaseRoundTripFinalWitnessTypes(t *testing.T) {
	t.Parallel()

	// Arrange: Build a retribution with final taproot witness enums and the
	// corresponding control blocks/blobs that must survive persistence.
	commitCtrlBlock := []byte("commit-ctrl-block")
	revokeCtrlBlock := []byte("revoke-ctrl-block")
	settledBlob := tlv.Blob("settled-blob")
	breachedBlob := tlv.Blob("breached-blob")

	retInfo := &retributionInfo{
		breachedOutputs: []breachedOutput{
			{
				outpoint: wire.OutPoint{Index: 1},
				witnessType: input.
					TaprootRemoteCommitSpendFinal,
				signDesc: input.SignDescriptor{
					ControlBlock: commitCtrlBlock,
				},
				resolutionBlob: fn.Some(settledBlob),
			},
			{
				outpoint:    wire.OutPoint{Index: 2},
				witnessType: input.TaprootCommitmentRevokeFinal,
				signDesc: input.SignDescriptor{
					ControlBlock: revokeCtrlBlock,
				},
				resolutionBlob: fn.Some(breachedBlob),
			},
		},
	}

	// Act: Persist the taproot briefcase, decode it again, then apply it
	// back to a fresh retribution shell.
	tapCase := taprootBriefcaseFromRetInfo(retInfo)

	var b bytes.Buffer
	require.NoError(t, tapCase.Encode(&b))

	decoded := newTaprootBriefcase()
	require.NoError(t, decoded.Decode(&b))

	restored := &retributionInfo{
		breachedOutputs: []breachedOutput{
			{
				outpoint: wire.OutPoint{Index: 1},
				witnessType: input.
					TaprootRemoteCommitSpendFinal,
			},
			{
				outpoint:    wire.OutPoint{Index: 2},
				witnessType: input.TaprootCommitmentRevokeFinal,
			},
		},
	}

	// Assert: The final taproot control blocks and blobs round-trip intact.
	require.NoError(t, applyTaprootRetInfo(decoded, restored))
	require.Equal(
		t, commitCtrlBlock,
		restored.breachedOutputs[0].signDesc.ControlBlock,
	)
	require.Equal(
		t, revokeCtrlBlock,
		restored.breachedOutputs[1].signDesc.ControlBlock,
	)
	require.Equal(
		t, settledBlob,
		restored.breachedOutputs[0].resolutionBlob.UnsafeFromSome(),
	)
	require.Equal(
		t, breachedBlob,
		restored.breachedOutputs[1].resolutionBlob.UnsafeFromSome(),
	)
}

// TestUpdateBreachInfoCountsFinalTaprootRevokedFunds verifies that final
// taproot revoked commitment outputs are included in the revoked-funds tally.
func TestUpdateBreachInfoCountsFinalTaprootRevokedFunds(t *testing.T) {
	t.Parallel()

	const revokedAmt = btcutil.Amount(1234)

	// Arrange: Create a breach with a single final taproot revoked output.
	breachInfo := &retributionInfo{
		breachedOutputs: []breachedOutput{
			{
				amt:         revokedAmt,
				outpoint:    wire.OutPoint{Index: 1},
				witnessType: input.TaprootCommitmentRevokeFinal,
			},
		},
	}

	// Act: Process a spend for that revoked output.
	total, revoked := updateBreachInfo(breachInfo, []spend{{
		index: 0,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        &wire.MsgTx{TxIn: []*wire.TxIn{{}}},
			SpenderInputIndex: 0,
		},
	}}, fn.None[lnwallet.AuxContractResolver]())

	// Assert: The amount contributes to both the total and revoked-funds
	// tallies and is removed from the remaining breach set.
	require.Equal(t, revokedAmt, total)
	require.Equal(t, revokedAmt, revoked)
	require.Empty(t, breachInfo.breachedOutputs)
}

// TestUpdateBreachInfoSecondLevelConversionNoAlias verifies that converting an
// HTLC to its second-level output neither modifies the HTLC's original output
// nor leaves the new sign descriptor pointing into the outputs slice, which is
// compacted when other outputs are resolved.
func TestUpdateBreachInfoSecondLevelConversionNoAlias(t *testing.T) {
	t.Parallel()

	// Arrange: Create a taproot breach with a revoked to_local output and
	// two HTLCs whose second-level outputs use distinct tap tweaks.
	toLocal := newTestJusticeOutput(
		t, 0, input.TaprootCommitmentRevoke, 1000,
	)
	htlc1 := newTestJusticeOutput(
		t, 1, input.TaprootHtlcOfferedRevoke, 1000,
	)
	htlc2 := newTestJusticeOutput(
		t, 2, input.TaprootHtlcAcceptedRevoke, 1000,
	)
	require.NotEqual(
		t, htlc1.secondLevelTapTweak, htlc2.secondLevelTapTweak,
	)

	originalOutput := htlc1.signDesc.Output
	breachInfo := &retributionInfo{
		breachedOutputs: []breachedOutput{toLocal, htlc1, htlc2},
	}

	// Act: The cheater takes the first HTLC to the second level. Then our
	// spend of the to_local output confirms, which compacts the outputs
	// slice and moves the second HTLC into the slot of the first one.
	secondLevelScript := bytes.Clone(originalOutput.PkScript)
	secondLevelTx := &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			Witness: wire.TxWitness{{1}, {2}, {3}},
		}},
		TxOut: []*wire.TxOut{{
			Value:    900,
			PkScript: secondLevelScript,
		}},
	}
	updateBreachInfo(breachInfo, []spend{{
		index: 1,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        secondLevelTx,
			SpenderInputIndex: 0,
			SpendingHeight:    42,
		},
	}}, fn.None[lnwallet.AuxContractResolver]())

	updateBreachInfo(breachInfo, []spend{{
		index: 0,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        &wire.MsgTx{TxIn: []*wire.TxIn{{}}},
			SpenderInputIndex: 0,
		},
	}}, fn.None[lnwallet.AuxContractResolver]())

	// Assert: The converted output keeps its own second-level tweak and
	// output, while the original HTLC output remains untouched.
	require.Len(t, breachInfo.breachedOutputs, 2)

	converted := breachInfo.breachedOutputs[0]
	require.Equal(
		t, input.TaprootHtlcSecondLevelRevoke, converted.witnessType,
	)
	require.Equal(t, secondLevelTx.TxHash(), converted.outpoint.Hash)
	require.Equal(
		t, htlc1.secondLevelTapTweak[:], converted.signDesc.TapTweak,
	)
	require.EqualValues(t, 900, converted.amt)
	require.EqualValues(t, 900, converted.signDesc.Output.Value)
	require.Equal(t, uint32(42), converted.confHeight)
	require.NotSame(t, originalOutput, converted.signDesc.Output)

	require.EqualValues(t, 1000, originalOutput.Value)

	// The new output must not share its script with the spending
	// transaction either.
	secondLevelScript[0] ^= 0xff
	require.NotEqual(
		t, secondLevelScript, converted.signDesc.Output.PkScript,
	)

	require.Equal(t, htlc2.outpoint, breachInfo.breachedOutputs[1].outpoint)
}

// TestUpdateBreachInfoSecondLevelRevokeSig verifies that the revocation
// signature for a converted HTLC's second-level output is valid after an
// earlier output has been removed, whether the removal is processed in the
// same update as the conversion or in a later one. Each HTLC's second-level
// output commits to its own auxiliary leaf, as in custom channels, so signing
// with the tap tweak of another HTLC would produce an invalid signature.
func TestUpdateBreachInfoSecondLevelRevokeSig(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		witnessType input.StandardWitnessType
		sameUpdate  bool
	}{{
		name:        "offered htlc, removal in the same update",
		witnessType: input.TaprootHtlcOfferedRevoke,
		sameUpdate:  true,
	}, {
		name:        "offered htlc, removal in a later update",
		witnessType: input.TaprootHtlcOfferedRevoke,
	}, {
		name:        "accepted htlc, removal in the same update",
		witnessType: input.TaprootHtlcAcceptedRevoke,
		sameUpdate:  true,
	}, {
		name:        "accepted htlc, removal in a later update",
		witnessType: input.TaprootHtlcAcceptedRevoke,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			testSecondLevelRevokeSig(
				t, tc.witnessType, tc.sameUpdate,
			)
		})
	}
}

// testSecondLevelRevokeSig builds a taproot breach with a revoked to_local
// output followed by two HTLCs. The cheater takes the first HTLC to the second
// level and the to_local output is resolved. The revocation witness for the
// converted output is then checked with the script engine.
func testSecondLevelRevokeSig(t *testing.T,
	witnessType input.StandardWitnessType, sameUpdate bool) {

	// Arrange: Derive the revocation key from a revocation base point and
	// a commitment secret, as the breach retribution does.
	revokeBasePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	commitSecret, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	delayPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	revokeKey := input.DeriveRevocationPubkey(
		revokeBasePriv.PubKey(), commitSecret.PubKey(),
	)

	// newHtlc creates a taproot HTLC whose second-level output commits to
	// an auxiliary leaf derived from the HTLC's index. Any distinct leaf
	// gives the second-level outputs different taproot roots. It also
	// returns the pkScript of the second-level output.
	newHtlc := func(index uint32,
		htlcType input.StandardWitnessType) (breachedOutput, []byte) {

		auxLeaf := txscript.NewBaseTapLeaf([]byte{
			txscript.OP_RETURN, txscript.OP_DATA_1, byte(index),
		})
		tree, err := input.TaprootSecondLevelScriptTree(
			revokeKey, delayPriv.PubKey(), 144, fn.Some(auxLeaf),
		)
		require.NoError(t, err)

		witnessScript, err := tree.WitnessScriptForPath(
			input.ScriptPathSuccess,
		)
		require.NoError(t, err)

		pkScript, err := input.PayToTaprootScript(tree.TaprootKey)
		require.NoError(t, err)

		htlc := newTestJusticeOutput(t, index, htlcType, 1000)
		htlc.signDesc.KeyDesc.PubKey = revokeBasePriv.PubKey()
		htlc.signDesc.DoubleTweak = commitSecret
		htlc.signDesc.SignMethod = input.TaprootKeySpendSignMethod
		htlc.signDesc.HashType = txscript.SigHashDefault
		htlc.secondLevelWitnessScript = witnessScript
		copy(htlc.secondLevelTapTweak[:], tree.TapTweak())

		return htlc, pkScript
	}

	toLocal := newTestJusticeOutput(
		t, 0, input.TaprootCommitmentRevoke, 1000,
	)
	htlc1, secondLevelPkScript := newHtlc(1, witnessType)
	htlc2, _ := newHtlc(2, input.TaprootHtlcAcceptedRevoke)
	require.NotEqual(
		t, htlc1.secondLevelTapTweak, htlc2.secondLevelTapTweak,
	)

	breachInfo := &retributionInfo{
		breachedOutputs: []breachedOutput{toLocal, htlc1, htlc2},
	}

	// Act: The cheater takes the first HTLC to the second level, and our
	// spend of the to_local output confirms. Both spends are processed in
	// one update, or the to_local spend in a later one.
	secondLevelTx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: htlc1.outpoint,
			Witness:          wire.TxWitness{{1}, {2}, {3}},
		}},
		TxOut: []*wire.TxOut{{
			Value:    900,
			PkScript: secondLevelPkScript,
		}},
	}
	conversion := spend{
		index: 1,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        secondLevelTx,
			SpenderInputIndex: 0,
		},
	}
	removal := spend{
		index: 0,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        &wire.MsgTx{TxIn: []*wire.TxIn{{}}},
			SpenderInputIndex: 0,
		},
	}

	noAux := fn.None[lnwallet.AuxContractResolver]()
	if sameUpdate {
		updateBreachInfo(
			breachInfo, []spend{conversion, removal}, noAux,
		)
	} else {
		updateBreachInfo(breachInfo, []spend{conversion}, noAux)
		updateBreachInfo(breachInfo, []spend{removal}, noAux)
	}

	// Assert: Sign a justice transaction that spends the converted output,
	// and run the witness through the script engine against the actual
	// second-level output.
	require.Len(t, breachInfo.breachedOutputs, 2)

	converted := &breachInfo.breachedOutputs[0]
	require.Equal(
		t, input.TaprootHtlcSecondLevelRevoke, converted.witnessType,
	)

	prevOut := secondLevelTx.TxOut[0]
	justiceTx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: converted.outpoint,
		}},
		TxOut: []*wire.TxOut{{
			Value:    800,
			PkScript: toLocal.signDesc.Output.PkScript,
		}},
	}
	prevOutFetcher := txscript.NewCannedPrevOutputFetcher(
		prevOut.PkScript, prevOut.Value,
	)
	hashCache := txscript.NewTxSigHashes(justiceTx, prevOutFetcher)

	signer := &input.MockSigner{
		Privkeys: []*btcec.PrivateKey{revokeBasePriv},
	}
	inputScript, err := converted.CraftInputScript(
		signer, justiceTx, hashCache, prevOutFetcher, 0,
	)
	require.NoError(t, err)
	justiceTx.TxIn[0].Witness = inputScript.Witness

	vm, err := txscript.NewEngine(
		prevOut.PkScript, justiceTx, 0, txscript.StandardVerifyFlags,
		nil, hashCache, prevOut.Value, prevOutFetcher,
	)
	require.NoError(t, err)
	require.NoError(t, vm.Execute())
}
