package contractcourt

import (
	"bytes"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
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
	"github.com/lightningnetwork/lnd/lntypes"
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

// TestBreachCreateJusticeTx tests that we create three different variants of
// the justice tx.
func TestBreachCreateJusticeTx(t *testing.T) {
	brar, _, _, _, _ := initBreachedState(t)

	// In this test we just want to check that the correct inputs are added
	// to the justice tx, not that we create a valid spend, so we just set
	// some params making the script generation succeed.
	aliceKeyPriv, _ := btcec.PrivKeyFromBytes(
		channels.AlicesPrivKey,
	)
	alicePubKey := aliceKeyPriv.PubKey()

	signDesc := &breachedOutputs[0].signDesc
	signDesc.KeyDesc.PubKey = alicePubKey
	signDesc.DoubleTweak = aliceKeyPriv

	// We'll test all the different types of outputs we'll sweep with the
	// justice tx.
	outputTypes := []input.StandardWitnessType{
		input.CommitmentNoDelay,
		input.CommitSpendNoDelayTweakless,
		input.CommitmentToRemoteConfirmed,
		input.CommitmentRevoke,
		input.HtlcAcceptedRevoke,
		input.HtlcOfferedRevoke,
		input.HtlcSecondLevelRevoke,
	}

	rBlob := fn.Some([]byte{0x01})

	breachedOutputs := make([]breachedOutput, len(outputTypes))
	for i, wt := range outputTypes {
		// Create a fake breached output for each type, ensuring they
		// have different outpoints for our logic to accept them.
		//
		// NOTE: although they are fake, we need to make sure the
		// outputs are not empty values, otherwise they will be equal
		// to `EmptyOutPoint` and `MultiPrevOutFetcher` will return an
		// error.
		op := breachedOutputs[0].outpoint
		op.Index = uint32(1000 + i)
		breachedOutputs[i] = makeBreachedOutput(
			&op,
			wt,
			// Second level scripts doesn't matter in this test.
			nil,
			signDesc,
			1,
			rBlob,
		)
	}

	// Create the justice transactions.
	justiceTxs, err := brar.createJusticeTx(breachedOutputs)
	require.NoError(t, err)
	require.NotNil(t, justiceTxs)

	// The spendAll tx should be spending all the outputs. This is the
	// "regular" justice transaction type.
	require.Len(t, justiceTxs.spendAll.justiceTx.TxIn, len(breachedOutputs))

	// The spendCommitOuts tx should be spending the 4 types of commit outs
	// (note that in practice there will be at most two commit outputs per
	// commit, but we test all 4 types here).
	require.Len(t, justiceTxs.spendCommitOuts.justiceTx.TxIn, 4)

	// Check that the spendHTLCs tx is spending the two revoked commitment
	// level HTLC output types.
	require.Len(t, justiceTxs.spendHTLCs.justiceTx.TxIn, 2)

	// Finally, check that the spendSecondLevelHTLCs txs are spending the
	// second level type.
	require.Len(t, justiceTxs.spendSecondLevelHTLCs, 1)
}

type justiceAuxNotification struct {
	req *sweep.BumpRequest
	tx  *wire.MsgTx
	fee btcutil.Amount
}

type justiceTestAuxSweeper struct {
	output       sweep.SweepOutput
	notification *justiceAuxNotification
	noOutput     bool
	failOutpoint *wire.OutPoint
	deriveCalls  int
}

func (j *justiceTestAuxSweeper) DeriveSweepAddr(inputs []input.Input,
	_ lnwallet.AddrWithKey) fn.Result[sweep.SweepOutput] {

	j.deriveCalls++
	for _, inp := range inputs {
		if j.failOutpoint != nil && inp.OutPoint() == *j.failOutpoint {
			return fn.Err[sweep.SweepOutput](
				errors.New("derive failed"),
			)
		}
	}
	if j.noOutput {
		return fn.Err[sweep.SweepOutput](nil)
	}

	return fn.Ok(j.output)
}

func (j *justiceTestAuxSweeper) ExtraBudgetForInputs(
	_ []input.Input) fn.Result[btcutil.Amount] {

	return fn.Ok(btcutil.Amount(0))
}

func (j *justiceTestAuxSweeper) NotifyBroadcast(req *sweep.BumpRequest,
	tx *wire.MsgTx, fee btcutil.Amount,
	_ map[wire.OutPoint]int) error {

	j.notification = &justiceAuxNotification{
		req: req,
		tx:  tx,
		fee: fee,
	}

	return nil
}

// TestSelectJusticeInputsEconomicHTLCs verifies that every ordinary revoked
// HTLC pays for its full marginal input weight, while custom outputs are kept
// because their Bitcoin amount does not express their asset value.
func TestSelectJusticeInputsEconomicHTLCs(t *testing.T) {
	signDesc := breachedOutputs[0].signDesc

	newOutput := func(index uint32, witnessType input.StandardWitnessType,
		value btcutil.Amount, blob fn.Option[tlv.Blob]) breachedOutput {

		op := breachedOutputs[0].outpoint
		op.Index = index

		sd := signDesc
		txOut := *signDesc.Output
		txOut.Value = int64(value)
		sd.Output = &txOut

		return makeBreachedOutput(
			&op, witnessType, nil, &sd, 1, blob,
		)
	}

	const feeRate = chainfee.SatPerKWeight(12_500)
	commitInput := newOutput(
		900, input.CommitmentNoDelay, btcutil.Amount(5e9),
		fn.None[tlv.Blob](),
	)

	testCases := []struct {
		name        string
		witnessType input.StandardWitnessType
	}{
		{
			name:        "accepted htlc",
			witnessType: input.HtlcAcceptedRevoke,
		},
		{
			name:        "offered htlc",
			witnessType: input.HtlcOfferedRevoke,
		},
		{
			name:        "taproot accepted htlc",
			witnessType: input.TaprootHtlcAcceptedRevoke,
		},
		{
			name:        "taproot offered htlc",
			witnessType: input.TaprootHtlcOfferedRevoke,
		},
		{
			name:        "second-level htlc",
			witnessType: input.HtlcSecondLevelRevoke,
		},
		{
			name:        "taproot second-level htlc",
			witnessType: input.TaprootHtlcSecondLevelRevoke,
		},
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var baseEstimate input.TxWeightEstimator
			baseEstimate.AddP2TROutput()
			require.NoError(
				t,
				commitInput.WitnessType().AddWeightEstimation(
					&baseEstimate,
				),
			)

			htlc := newOutput(
				uint32(901+i), tc.witnessType, 1,
				fn.None[tlv.Blob](),
			)
			trialEstimate := baseEstimate
			require.NoError(
				t, addJusticeInputWeight(&trialEstimate, &htlc),
			)
			marginalWeight := trialEstimate.Weight() -
				baseEstimate.Weight()

			// This value pays the witness fee but not the input's
			// base
			// bytes. The incomplete private candidate admitted it.
			baseWeight := lntypes.WeightUnit(
				input.InputSize * blockchain.WitnessScaleFactor,
			)
			witnessOnlyWeight := marginalWeight - baseWeight
			witnessOnlyValue := feeRate.FeeForWeight(
				witnessOnlyWeight,
			) + 1
			htlc = newOutput(
				uint32(901+i), tc.witnessType, witnessOnlyValue,
				fn.None[tlv.Blob](),
			)

			selected, _ := selectJusticeInputs(
				feeRate, &commitInput, &htlc,
			)
			require.Len(t, selected, 1)
			require.Equal(
				t, commitInput.outpoint, selected[0].OutPoint(),
			)

			// One satoshi above the full marginal fee is included.
			htlcValue := feeRate.FeeForWeight(marginalWeight) + 1
			htlc = newOutput(
				uint32(901+i), tc.witnessType, htlcValue,
				fn.None[tlv.Blob](),
			)
			selected, _ = selectJusticeInputs(
				feeRate, &commitInput, &htlc,
			)
			require.Len(t, selected, 2)
		})
	}

	// A custom HTLC at the same uneconomical Bitcoin value is retained.
	customHTLC := newOutput(
		999, input.TaprootHtlcAcceptedRevoke, 1,
		fn.Some(tlv.Blob{1}),
	)
	selected, _ := selectJusticeInputs(
		feeRate, &commitInput, &customHTLC,
	)
	require.Len(t, selected, 2)
}

// TestJusticeInputWeightAnchorHTLC verifies that a confirmed legacy HTLC uses
// its actual three-byte-longer witness script for both economic selection and
// construction, then executes the resulting revocation witness.
func TestJusticeInputWeightAnchorHTLC(t *testing.T) {
	brar, _, _, _, _ := initBreachedState(t)

	alicePriv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	alicePub := alicePriv.PubKey()
	revokePub := input.DeriveRevocationPubkey(alicePub, alicePub)
	witnessScript, err := input.ReceiverHTLCScript(
		500, alicePub, alicePub, revokePub, make([]byte, 32), true,
	)
	require.NoError(t, err)
	pkScript, err := input.WitnessScriptHash(witnessScript)
	require.NoError(t, err)

	op := breachedOutputs[0].outpoint
	op.Index = 4000
	txOut := &wire.TxOut{
		Value:    1_000_000,
		PkScript: pkScript,
	}
	signDesc := input.SignDescriptor{
		KeyDesc: keychain.KeyDescriptor{
			PubKey: alicePub,
		},
		DoubleTweak:   alicePriv,
		WitnessScript: witnessScript,
		Output:        txOut,
		HashType:      txscript.SigHashAll,
	}
	htlc := makeBreachedOutput(
		&op, input.HtlcOfferedRevoke, nil, &signDesc, 1,
		fn.None[tlv.Blob](),
	)

	var baseEstimate input.TxWeightEstimator
	baseEstimate.AddP2TROutput()
	exactEstimate := baseEstimate
	require.NoError(t, addJusticeInputWeight(&exactEstimate, &htlc))

	expectedUpperBound := wire.VarIntSerializeSize(3) +
		wire.VarIntSerializeSize(73) + 73 +
		wire.VarIntSerializeSize(33) + 33 +
		wire.VarIntSerializeSize(uint64(len(witnessScript))) +
		len(witnessScript)
	expectedEstimate := baseEstimate
	expectedEstimate.AddWitnessInput(
		lntypes.WeightUnit(expectedUpperBound),
	)
	require.Equal(t, expectedEstimate.Weight(), exactEstimate.Weight())

	// Build the old non-anchor bound explicitly. HtlcOfferedRevoke now uses
	// the confirmed accepted-script upper bound, which is deliberately
	// larger
	// than the exact script in this fixture.
	nonAnchorEstimate := baseEstimate
	nonAnchorEstimate.AddWitnessInput(
		input.OfferedHtlcPenaltyWitnessSize,
	)
	require.Equal(
		t, lntypes.WeightUnit(
			len(witnessScript)-input.OfferedHtlcScriptSize,
		),
		exactEstimate.Weight()-nonAnchorEstimate.Weight(),
	)

	// A value just above the non-anchor marginal fee is still below the
	// actual confirmed-script marginal fee and must be deferred.
	const feeRate = chainfee.SatPerKWeight(12_500)
	nonAnchorMarginal :=
		nonAnchorEstimate.Weight() - baseEstimate.Weight() -
			input.WitnessHeaderSize
	txOut.Value = int64(feeRate.FeeForWeight(nonAnchorMarginal) + 1)
	htlc.amt = btcutil.Amount(txOut.Value)
	selected, _ := selectJusticeInputs(feeRate, &htlc)
	require.Empty(t, selected)

	// Restore an economic value, construct the signed transaction, and
	// validate the witness against the actual anchor HTLC output.
	txOut.Value = 1_000_000
	htlc.amt = btcutil.Amount(txOut.Value)
	sweepTx, err := brar.createSweepTx(feeRate, &htlc)
	require.NoError(t, err)
	require.NotNil(t, sweepTx)
	require.Len(t, sweepTx.justiceTx.TxIn, 1)

	witnessSize := sweepTx.justiceTx.TxIn[0].Witness.SerializeSize()
	require.LessOrEqual(t, witnessSize, expectedUpperBound)

	prevOutFetcher := txscript.NewCannedPrevOutputFetcher(
		txOut.PkScript, txOut.Value,
	)
	hashCache := txscript.NewTxSigHashes(
		sweepTx.justiceTx, prevOutFetcher,
	)
	vm, err := txscript.NewEngine(
		txOut.PkScript, sweepTx.justiceTx, 0,
		txscript.StandardVerifyFlags, nil, hashCache, txOut.Value,
		prevOutFetcher,
	)
	require.NoError(t, err)
	require.NoError(t, vm.Execute())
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

// TestLeaseBreachOutputs verifies canonical lease recognition, persisted
// record recovery, justice grouping, and the signed locked transaction.
func TestLeaseBreachOutputs(t *testing.T) {
	brar, _, _, _, _ := initBreachedState(t)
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

	const expiry = 500_000
	lease := testLeaseBreachOutput(t, expiry, breachOutPoints[0])
	require.Equal(
		t, input.LeaseCommitmentToRemoteConfirmed, lease.witnessType,
	)
	lockTime, ok := lease.RequiredLockTime()
	require.True(t, ok)
	require.EqualValues(t, expiry, lockTime)
	require.EqualValues(t, 1, lease.BlocksToMaturity())

	// Simulate the witness type written by an older node. Decoding the
	// record must recover the lease invariant without changing its format.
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

	immediate := testConfirmedBreachOutput(t, breachOutPoints[1])
	txs, err := brar.createJusticeTx(
		[]breachedOutput{restored, immediate},
	)
	require.NoError(t, err)
	require.Len(t, txs.spendAll.justiceTx.TxIn, 1)
	require.Equal(
		t, immediate.outpoint,
		txs.spendAll.justiceTx.TxIn[0].PreviousOutPoint,
	)
	require.Zero(t, txs.spendAll.justiceTx.LockTime)
	require.Len(t, txs.spendLocked.justiceTx.TxIn, 1)
	require.Equal(
		t, restored.outpoint,
		txs.spendLocked.justiceTx.TxIn[0].PreviousOutPoint,
	)
	require.EqualValues(t, expiry, txs.spendLocked.justiceTx.LockTime)
	require.EqualValues(t, 1, txs.spendLocked.justiceTx.TxIn[0].Sequence)

	tx := txs.spendLocked.justiceTx
	fetcher := txscript.NewCannedPrevOutputFetcher(
		restored.signDesc.Output.PkScript,
		restored.signDesc.Output.Value,
	)
	hashes := txscript.NewTxSigHashes(tx, fetcher)
	engine, err := txscript.NewEngine(
		restored.signDesc.Output.PkScript, tx, 0,
		txscript.StandardVerifyFlags, nil, hashes,
		restored.signDesc.Output.Value, fetcher,
	)
	require.NoError(t, err)
	require.NoError(t, engine.Execute())

	// An uneconomical immediate group must not block the valuable lease
	// output, and the lease remains recoverable when it is the only output.
	tiny := immediate
	tiny.signDesc.Output = &wire.TxOut{
		Value:    1,
		PkScript: immediate.signDesc.Output.PkScript,
	}
	txs, err = brar.createJusticeTx([]breachedOutput{tiny})
	require.NoError(t, err)
	require.Nil(t, txs.spendAll)
	txs, err = brar.createJusticeTx([]breachedOutput{restored, tiny})
	require.NoError(t, err)
	require.Nil(t, txs.spendAll)
	require.NotNil(t, txs.spendLocked)
	txs, err = brar.createJusticeTx([]breachedOutput{restored})
	require.NoError(t, err)
	require.Nil(t, txs.spendAll)
	require.NotNil(t, txs.spendLocked)
}

// TestLeaseBreachPublication verifies that immediate justice remains batched
// separately and that the lease transaction is never submitted before its
// absolute maturity height.
func TestLeaseBreachPublication(t *testing.T) {
	const expiry = 500_000

	brar, _, _, _, _ := initBreachedState(t)
	published := make(chan *wire.MsgTx, 4)
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		published <- tx

		return nil
	}

	lease := testLeaseBreachOutput(t, expiry, breachOutPoints[0])
	immediate := testConfirmedBreachOutput(t, breachOutPoints[1])
	conf := &chainntnfs.ConfirmationEvent{
		Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
	}
	conf.Confirmed <- &chainntnfs.TxConfirmation{
		BlockHeight: expiry - 2,
	}
	info := &retributionInfo{
		breachHeight:    expiry - 2,
		breachedOutputs: []breachedOutput{lease, immediate},
	}
	brar.wg.Add(1)
	go brar.exactRetribution(conf, info)

	select {
	case initial := <-published:
		require.Zero(t, initial.LockTime)
		require.Len(t, initial.TxIn, 1)
		require.Equal(
			t, immediate.outpoint,
			initial.TxIn[0].PreviousOutPoint,
		)
	case <-time.After(defaultTimeout):
		t.Fatal("immediate justice transaction was not published")
	}

	notifier, ok := brar.cfg.Notifier.(*mock.SpendNotifier)
	require.True(t, ok)
	select {
	case notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: expiry - 1}:
	case <-time.After(defaultTimeout):
		t.Fatal("pre-maturity block notification was not accepted")
	}
	select {
	case tx := <-published:
		require.FailNowf(t, "unexpected test result",
			"transaction published before lease maturity: %v", tx)
	case <-time.After(100 * time.Millisecond):
	}

	select {
	case notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: expiry}:
	case <-time.After(defaultTimeout):
		t.Fatal("maturity block notification was not accepted")
	}
	select {
	case mature := <-published:
		require.EqualValues(t, expiry, mature.LockTime)
		require.Len(t, mature.TxIn, 1)
		require.Equal(
			t, lease.outpoint, mature.TxIn[0].PreviousOutPoint,
		)
	case <-time.After(defaultTimeout):
		t.Fatal(
			"lease justice transaction was not published at " +
				"maturity",
		)
	}
}

// TestMatureLeaseBreachPublication verifies that a restored worker publishes a
// lease output immediately when its confirmation arrives at or after expiry.
func TestMatureLeaseBreachPublication(t *testing.T) {
	const expiry = 500_000

	brar, _, _, _, _ := initBreachedState(t)
	published := make(chan *wire.MsgTx, 1)
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		published <- tx

		return nil
	}

	lease := testLeaseBreachOutput(t, expiry, breachOutPoints[0])
	conf := &chainntnfs.ConfirmationEvent{
		Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
	}
	conf.Confirmed <- &chainntnfs.TxConfirmation{BlockHeight: expiry}
	info := &retributionInfo{
		breachHeight:    expiry - 2,
		breachedOutputs: []breachedOutput{lease},
	}
	brar.wg.Add(1)
	go brar.exactRetribution(conf, info)

	select {
	case mature := <-published:
		require.EqualValues(t, expiry, mature.LockTime)
		require.Equal(
			t, lease.outpoint, mature.TxIn[0].PreviousOutPoint,
		)
	case <-time.After(defaultTimeout):
		t.Fatal("already-mature lease transaction was not published")
	}
}

// TestDeferredLeaseBreachPublication verifies that an uneconomical locked
// group remains owned by the breach worker and is reconsidered before expiry.
func TestDeferredLeaseBreachPublication(t *testing.T) {
	const expiry = 500_000

	brar, _, _, _, _ := initBreachedState(t)
	estimator := &chainfee.MockEstimator{}
	estimator.On(
		"EstimateFeePerKW", uint32(justiceTxConfTarget),
	).Return(chainfee.SatPerKWeight(12_500), nil).Once()
	estimator.On(
		"EstimateFeePerKW", uint32(justiceTxConfTarget),
	).Return(chainfee.SatPerKWeight(253), nil).Once()
	brar.cfg.Estimator = estimator

	published := make(chan *wire.MsgTx, 1)
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		published <- tx

		return nil
	}

	lease := testLeaseBreachOutput(t, expiry, breachOutPoints[0])
	lease.amt = 1_000
	lease.signDesc.Output.Value = 1_000
	conf := &chainntnfs.ConfirmationEvent{
		Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
	}
	conf.Confirmed <- &chainntnfs.TxConfirmation{
		BlockHeight: expiry - 2,
	}
	info := &retributionInfo{
		breachHeight:    expiry - 2,
		breachedOutputs: []breachedOutput{lease},
	}
	brar.wg.Add(1)
	go brar.exactRetribution(conf, info)

	notifier, ok := brar.cfg.Notifier.(*mock.SpendNotifier)
	require.True(t, ok)
	select {
	case notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: expiry - 1}:
	case <-time.After(defaultTimeout):
		t.Fatal("economic retry block notification was not accepted")
	}
	select {
	case tx := <-published:
		t.Fatalf("deferred lease published before maturity: %v", tx)
	case <-time.After(100 * time.Millisecond):
	}

	select {
	case notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: expiry}:
	case <-time.After(defaultTimeout):
		t.Fatal("maturity block notification was not accepted")
	}
	select {
	case mature := <-published:
		require.EqualValues(t, expiry, mature.LockTime)
		require.Equal(
			t, lease.outpoint, mature.TxIn[0].PreviousOutPoint,
		)
	case <-time.After(defaultTimeout):
		t.Fatal("reconsidered lease was not published at maturity")
	}

	estimator.AssertExpectations(t)
}

// TestTimestampLeaseBreachPublication verifies that timestamp locktimes use a
// conservative median-time-past proof instead of being compared to height.
func TestTimestampLeaseBreachPublication(t *testing.T) {
	expiry := uint32(txscript.LockTimeThreshold)
	brar, _, _, _, _ := initBreachedState(t)
	published := make(chan *wire.MsgTx, 1)
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		published <- tx

		return nil
	}

	lease := testLeaseBreachOutput(t, expiry, breachOutPoints[0])
	conf := &chainntnfs.ConfirmationEvent{
		Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
	}
	conf.Confirmed <- &chainntnfs.TxConfirmation{BlockHeight: 100}
	info := &retributionInfo{
		breachHeight:    100,
		breachedOutputs: []breachedOutput{lease},
	}
	brar.wg.Add(1)
	go brar.exactRetribution(conf, info)

	notifier, ok := brar.cfg.Notifier.(*mock.SpendNotifier)
	require.True(t, ok)
	var prevHash chainhash.Hash
	makeEpoch := func(height int32) *chainntnfs.BlockEpoch {
		header := &wire.BlockHeader{
			PrevBlock: prevHash,
			Timestamp: time.Unix(int64(expiry)+1, 0),
			Nonce:     uint32(height),
		}
		hash := header.BlockHash()
		prevHash = hash

		return &chainntnfs.BlockEpoch{
			Height:      height,
			Hash:        &hash,
			BlockHeader: header,
		}
	}
	for height := int32(101); height < 106; height++ {
		select {
		case notifier.EpochChan <- makeEpoch(height):
		case <-time.After(defaultTimeout):
			t.Fatal("timestamp maturity block was not accepted")
		}
	}
	select {
	case tx := <-published:
		t.Fatalf("timestamp lease published before MTP proof: %v", tx)
	case <-time.After(100 * time.Millisecond):
	}

	// A replacement branch at the next expected height cannot complete the
	// old branch's timestamp proof.
	forkHeader := &wire.BlockHeader{
		PrevBlock: chainhash.Hash{1},
		Timestamp: time.Unix(int64(expiry)+1, 0),
		Nonce:     106,
	}
	forkHash := forkHeader.BlockHash()
	prevHash = forkHash
	select {
	case notifier.EpochChan <- &chainntnfs.BlockEpoch{
		Height:      106,
		Hash:        &forkHash,
		BlockHeader: forkHeader,
	}:
	case <-time.After(defaultTimeout):
		t.Fatal("replacement branch block was not accepted")
	}
	for height := int32(107); height < 111; height++ {
		select {
		case notifier.EpochChan <- makeEpoch(height):
		case <-time.After(defaultTimeout):
			t.Fatal("replacement timestamp block was not accepted")
		}
	}
	select {
	case tx := <-published:
		t.Fatalf("replacement branch reused stale MTP proof: %v", tx)
	case <-time.After(100 * time.Millisecond):
	}

	select {
	case notifier.EpochChan <- makeEpoch(111):
	case <-time.After(defaultTimeout):
		t.Fatal("final timestamp maturity block was not accepted")
	}
	select {
	case mature := <-published:
		require.Equal(t, expiry, mature.LockTime)
		require.Equal(
			t, lease.outpoint, mature.TxIn[0].PreviousOutPoint,
		)
	case <-time.After(defaultTimeout):
		t.Fatal("timestamp lease was not published after MTP proof")
	}
}

// TestLeaseRetryErrorPreservesCachedPublication verifies that a failed rebuild
// of one group does not suppress an already-signed transaction from another.
func TestLeaseRetryErrorPreservesCachedPublication(t *testing.T) {
	t.Run("immediate split", func(t *testing.T) {
		brar, _, _, _, _ := initBreachedState(t)
		estimator := &chainfee.MockEstimator{}
		estimator.On(
			"EstimateFeePerKW", uint32(justiceTxConfTarget),
		).Return(chainfee.SatPerKWeight(253), nil).Once()
		estimator.On(
			"EstimateFeePerKW", uint32(justiceTxConfTarget),
		).Return(
			chainfee.SatPerKWeight(0), errors.New("estimator down"),
		).Once()
		brar.cfg.Estimator = estimator

		published := make(chan *wire.MsgTx, 2)
		brar.cfg.PublishTransaction = func(
			tx *wire.MsgTx, _ string) error {

			published <- tx

			return nil
		}

		lease := testLeaseBreachOutput(t, 1_000, breachOutPoints[0])
		lease.amt = 1
		lease.signDesc.Output.Value = 1
		immediate := testConfirmedBreachOutput(t, breachOutPoints[1])
		conf := &chainntnfs.ConfirmationEvent{
			Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
		}
		conf.Confirmed <- &chainntnfs.TxConfirmation{BlockHeight: 100}
		info := &retributionInfo{
			breachHeight: 100,
			breachedOutputs: []breachedOutput{
				lease, immediate,
			},
		}
		brar.wg.Add(1)
		go brar.exactRetribution(conf, info)

		select {
		case <-published:
		case <-time.After(defaultTimeout):
			t.Fatal(
				"initial immediate transaction was not " +
					"published",
			)
		}

		require.IsType(t, (*mock.SpendNotifier)(nil), brar.cfg.Notifier)
		notifier, _ := brar.cfg.Notifier.(*mock.SpendNotifier)
		select {
		case notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: 104}:
		case <-time.After(defaultTimeout):
			t.Fatal("split block notification was not accepted")
		}
		select {
		case split := <-published:
			require.Equal(
				t, immediate.outpoint,
				split.TxIn[0].PreviousOutPoint,
			)
		case <-time.After(defaultTimeout):
			t.Fatal("cached immediate split was suppressed")
		}

		estimator.AssertExpectations(t)
	})

	t.Run("mature lease", func(t *testing.T) {
		brar, _, _, _, _ := initBreachedState(t)
		estimator := &chainfee.MockEstimator{}
		estimator.On(
			"EstimateFeePerKW", uint32(justiceTxConfTarget),
		).Return(chainfee.SatPerKWeight(253), nil).Once()
		estimator.On(
			"EstimateFeePerKW", uint32(justiceTxConfTarget),
		).Return(
			chainfee.SatPerKWeight(0), errors.New("estimator down"),
		).Once()
		brar.cfg.Estimator = estimator

		published := make(chan *wire.MsgTx, 2)
		brar.cfg.PublishTransaction = func(
			tx *wire.MsgTx, _ string) error {

			published <- tx

			return nil
		}

		lease := testLeaseBreachOutput(t, 100, breachOutPoints[0])
		immediate := testConfirmedBreachOutput(t, breachOutPoints[1])
		immediate.amt = 1
		immediate.signDesc.Output.Value = 1
		conf := &chainntnfs.ConfirmationEvent{
			Confirmed: make(chan *chainntnfs.TxConfirmation, 1),
		}
		conf.Confirmed <- &chainntnfs.TxConfirmation{BlockHeight: 100}
		info := &retributionInfo{
			breachHeight: 100,
			breachedOutputs: []breachedOutput{
				lease, immediate,
			},
		}
		brar.wg.Add(1)
		go brar.exactRetribution(conf, info)

		select {
		case <-published:
		case <-time.After(defaultTimeout):
			t.Fatal("initial mature lease was not published")
		}

		require.IsType(t, (*mock.SpendNotifier)(nil), brar.cfg.Notifier)
		notifier, _ := brar.cfg.Notifier.(*mock.SpendNotifier)
		select {
		case notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: 101}:
		case <-time.After(defaultTimeout):
			t.Fatal(
				"lease retry block notification was not " +
					"accepted",
			)
		}
		select {
		case retry := <-published:
			require.Equal(
				t, lease.outpoint,
				retry.TxIn[0].PreviousOutPoint,
			)
		case <-time.After(defaultTimeout):
			t.Fatal("cached mature lease was suppressed")
		}

		estimator.AssertExpectations(t)
	})
}

// TestSelectJusticeInputsCompactSizeBoundary verifies that the marginal fee
// includes the input-count encoding growth when the 253rd input is added.
func TestSelectJusticeInputsCompactSizeBoundary(t *testing.T) {
	const feeRate = chainfee.SatPerKWeight(12_500)

	signDesc := breachedOutputs[0].signDesc
	newOutput := func(index uint32,
		witnessType input.StandardWitnessType,
		value btcutil.Amount) breachedOutput {

		op := breachedOutputs[0].outpoint
		op.Index = index

		sd := signDesc
		txOut := *signDesc.Output
		txOut.Value = int64(value)
		sd.Output = &txOut

		return makeBreachedOutput(
			&op, witnessType, nil, &sd, 1, fn.None[tlv.Blob](),
		)
	}

	// Calculate the marginal weight immediately before the CompactSize
	// boundary, when adding the 252nd input still uses a one-byte count.
	var beforeBoundary input.TxWeightEstimator
	beforeBoundary.AddP2TROutput()
	for range 251 {
		require.NoError(
			t, input.CommitmentNoDelay.AddWeightEstimation(
				&beforeBoundary,
			),
		)
	}
	withoutBoundary := beforeBoundary
	require.NoError(
		t, input.TaprootHtlcAcceptedRevoke.AddWeightEstimation(
			&withoutBoundary,
		),
	)
	preBoundaryWeight := withoutBoundary.Weight() - beforeBoundary.Weight()

	// The candidate pays one satoshi more than that pre-boundary fee. It
	// must still be rejected as the 253rd input because that addition also
	// expands the input-count encoding.
	htlcValue := feeRate.FeeForWeight(preBoundaryWeight) + 1
	inputs := make([]input.Input, 0, 253)
	for i := range 252 {
		commitInput := newOutput(
			uint32(1000+i), input.CommitmentNoDelay,
			btcutil.Amount(5e9),
		)
		inputs = append(inputs, &commitInput)
	}
	htlc := newOutput(2000, input.TaprootHtlcAcceptedRevoke, htlcValue)
	inputs = append(inputs, &htlc)

	selected, _ := selectJusticeInputs(feeRate, inputs...)
	require.Len(t, selected, 252)
}

// TestSelectJusticeInputsAttackShape verifies that the maximum legacy HTLC
// shape cannot charge its input fees to the retained commitment balance.
func TestSelectJusticeInputsAttackShape(t *testing.T) {
	const (
		feeRate     = chainfee.SatPerKWeight(7_500)
		htlcValue   = btcutil.Amount(354)
		htlcPerSide = 483
	)

	signDesc := breachedOutputs[0].signDesc
	newOutput := func(index uint32,
		witnessType input.StandardWitnessType,
		value btcutil.Amount) breachedOutput {

		op := breachedOutputs[0].outpoint
		op.Index = index

		sd := signDesc
		txOut := *signDesc.Output
		txOut.Value = int64(value)
		sd.Output = &txOut

		return makeBreachedOutput(
			&op, witnessType, nil, &sd, 1, fn.None[tlv.Blob](),
		)
	}

	commitInput := newOutput(
		3000, input.CommitmentNoDelay, btcutil.Amount(5e9),
	)
	inputs := make([]input.Input, 0, 1+2*htlcPerSide)
	inputs = append(inputs, &commitInput)
	for i := range htlcPerSide {
		accepted := newOutput(
			uint32(3001+i), input.HtlcAcceptedRevoke, htlcValue,
		)
		offered := newOutput(
			uint32(3001+htlcPerSide+i),
			input.HtlcOfferedRevoke, htlcValue,
		)
		inputs = append(inputs, &accepted, &offered)
	}

	selected, _ := selectJusticeInputs(feeRate, inputs...)
	require.Len(t, selected, 1)
	require.Equal(t, commitInput.outpoint, selected[0].OutPoint())
}

// TestSelectJusticeInputsSharesWitnessHeader verifies that an HTLC-only batch
// treats the SegWit marker and flag as one fixed transaction cost instead of
// charging the same two weight units to every first candidate.
func TestSelectJusticeInputsSharesWitnessHeader(t *testing.T) {
	const (
		feeRate = chainfee.SatPerKWeight(12_500)
		nInputs = 200
	)

	witnessType := input.TaprootHtlcAcceptedRevoke
	witnessWeight, _, err := witnessType.SizeUpperBound()
	require.NoError(t, err)
	inputWeight := lntypes.WeightUnit(
		input.InputSize*blockchain.WitnessScaleFactor,
	) + witnessWeight
	value := feeRate.FeeForWeight(inputWeight) + 20

	signDesc := breachedOutputs[0].signDesc
	inputs := make([]input.Input, 0, nInputs)
	for i := range nInputs {
		op := breachedOutputs[0].outpoint
		op.Index = uint32(5000 + i)

		sd := signDesc
		txOut := *signDesc.Output
		txOut.Value = int64(value)
		sd.Output = &txOut
		htlc := makeBreachedOutput(
			&op, witnessType, nil, &sd, 1, fn.None[tlv.Blob](),
		)
		inputs = append(inputs, &htlc)
	}

	selected, txWeight := selectJusticeInputs(feeRate, inputs...)
	require.Len(t, selected, nInputs)
	totalValue := btcutil.Amount(nInputs) * value
	change := totalValue - feeRate.FeeForWeight(txWeight)
	require.GreaterOrEqual(
		t, change, lnwallet.DustLimitForSize(input.P2TRSize),
	)
}

// TestCreateSweepTxDefersDustHTLCSet verifies that an HTLC which pays its
// marginal input fee is still deferred when it cannot also fund the fixed
// transaction cost and a non-dust sweep output.
func TestCreateSweepTxDefersDustHTLCSet(t *testing.T) {
	brar, _, _, _, _ := initBreachedState(t)
	var scriptCalls int
	brar.cfg.GenSweepScript = func() fn.Result[lnwallet.AddrWithKey] {
		scriptCalls++

		return fn.Ok(lnwallet.AddrWithKey{})
	}

	const feeRate = chainfee.SatPerKWeight(12_500)
	witnessType := input.HtlcAcceptedRevoke

	op := breachedOutputs[0].outpoint
	op.Index = 2001
	signDesc := breachedOutputs[0].signDesc
	txOut := *signDesc.Output
	signDesc.Output = &txOut
	htlc := makeBreachedOutput(
		&op, witnessType, nil, &signDesc, 1, fn.None[tlv.Blob](),
	)

	var weightEstimate input.TxWeightEstimator
	weightEstimate.AddP2TROutput()
	require.NoError(t, addJusticeInputWeight(&weightEstimate, &htlc))

	// Production justice sweeps derive a P2TR delivery script, which is
	// also the output type included in the weight estimate.
	dustLimit := lnwallet.DustLimitForSize(input.P2TRSize)
	value := feeRate.FeeForWeight(weightEstimate.Weight()) + dustLimit - 1
	txOut.Value = int64(value)
	htlc.amt = value

	selected, _ := selectJusticeInputs(feeRate, &htlc)
	require.Len(t, selected, 1)

	sweepTx, err := brar.createSweepTx(feeRate, &htlc)
	require.NoError(t, err)
	require.Nil(t, sweepTx)
	require.Zero(t, scriptCalls)
}

// TestCreateSweepTxCachesAddressForDeferredAuxSet verifies that a configured
// auxiliary provider which returns no output cannot consume a fresh wallet
// address on every deferred retry.
func TestCreateSweepTxCachesAddressForDeferredAuxSet(t *testing.T) {
	brar, _, _, _, _ := initBreachedState(t)

	var scriptCalls int
	deliveryScript := bytes.Repeat([]byte{0x51}, input.P2TRSize)
	brar.cfg.GenSweepScript = func() fn.Result[lnwallet.AddrWithKey] {
		scriptCalls++

		return fn.Ok(lnwallet.AddrWithKey{
			DeliveryAddress: deliveryScript,
		})
	}
	auxSweeper := &justiceTestAuxSweeper{noOutput: true}
	brar.cfg.AuxSweeper = fn.Some[sweep.AuxSweeper](auxSweeper)

	const feeRate = chainfee.SatPerKWeight(12_500)
	witnessType := input.HtlcAcceptedRevoke
	op := breachedOutputs[0].outpoint
	op.Index = 2003
	signDesc := breachedOutputs[0].signDesc
	txOut := *signDesc.Output
	signDesc.Output = &txOut
	htlc := makeBreachedOutput(
		&op, witnessType, nil, &signDesc, 1, fn.None[tlv.Blob](),
	)

	var weightEstimate input.TxWeightEstimator
	weightEstimate.AddP2TROutput()
	require.NoError(t, addJusticeInputWeight(&weightEstimate, &htlc))
	value := feeRate.FeeForWeight(weightEstimate.Weight()) +
		lnwallet.DustLimitForSize(input.P2TRSize) - 1
	txOut.Value = int64(value)
	htlc.amt = value

	sweepAddr := fn.None[lnwallet.AddrWithKey]()
	for range 2 {
		sweepTx, err := brar.createSweepTxWithSweepAddr(
			feeRate, &sweepAddr, &htlc,
		)
		require.NoError(t, err)
		require.Nil(t, sweepTx)
	}
	require.Equal(t, 1, scriptCalls)
	require.Equal(t, 2, auxSweeper.deriveCalls)
}

// TestCreateSweepTxPreservesAuxiliaryOutput verifies that a dust Bitcoin
// remainder is added to the fee without dropping the required auxiliary
// output, and that publication reports the exact candidate to the auxiliary
// sweeper.
func TestCreateSweepTxPreservesAuxiliaryOutput(t *testing.T) {
	brar, _, _, _, _ := initBreachedState(t)

	auxOutput := sweep.SweepOutput{
		TxOut: wire.TxOut{
			Value:    1_000,
			PkScript: bytes.Repeat([]byte{0x51}, input.P2TRSize),
		},
		IsExtra: true,
	}
	auxSweeper := &justiceTestAuxSweeper{output: auxOutput}
	brar.cfg.AuxSweeper = fn.Some[sweep.AuxSweeper](auxSweeper)

	aliceKeyPriv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	signDesc := breachedOutputs[0].signDesc
	signDesc.KeyDesc.PubKey = aliceKeyPriv.PubKey()
	signDesc.DoubleTweak = aliceKeyPriv

	op := breachedOutputs[0].outpoint
	op.Index = 2002
	txOut := *signDesc.Output
	signDesc.Output = &txOut
	customInput := makeBreachedOutput(
		&op, input.CommitmentNoDelay, nil, &signDesc, 1,
		fn.Some(tlv.Blob{1}),
	)

	const feeRate = chainfee.SatPerKWeight(12_500)
	_, txWeight := selectJusticeInputs(feeRate, &customInput)
	txOut.Value = int64(
		feeRate.FeeForWeight(txWeight) +
			btcutil.Amount(auxOutput.Value),
	)
	customInput.amt = btcutil.Amount(txOut.Value)

	sweepTx, err := brar.createSweepTx(feeRate, &customInput)
	require.NoError(t, err)
	require.NotNil(t, sweepTx)
	require.Len(t, sweepTx.justiceTx.TxOut, 1)
	require.Equal(t, auxOutput.TxOut, *sweepTx.justiceTx.TxOut[0])
	require.Equal(
		t, btcutil.Amount(txOut.Value-auxOutput.Value), sweepTx.fee,
	)

	var published *wire.MsgTx
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		require.NotNil(t, auxSweeper.notification)
		published = tx

		return nil
	}
	require.NoError(t, brar.publishJusticeTx(sweepTx, "justice"))
	require.Same(t, sweepTx.justiceTx, published)

	notification := auxSweeper.notification
	require.NotNil(t, notification)
	require.Same(t, sweepTx.justiceTx, notification.tx)
	require.Equal(t, sweepTx.fee, notification.fee)
	require.Len(t, notification.req.Inputs, 1)
	require.Equal(
		t, customInput.outpoint, notification.req.Inputs[0].OutPoint(),
	)
	require.Equal(t, sweepTx.sweepAddr, notification.req.DeliveryAddress)
	require.True(t, notification.req.ExtraTxOut.IsSome())
	require.Equal(
		t, auxOutput, notification.req.ExtraTxOut.UnwrapOr(auxOutput),
	)
}

type publAssertion func(*testing.T, map[wire.OutPoint]struct{},
	chan *wire.MsgTx, chainhash.Hash) *wire.MsgTx

type breachTest struct {
	name string

	// spend2ndLevel requests that second level htlcs be spent *again*, as
	// if by a remote party or watchtower. The outpoint of the second level
	// htlc is in effect "re-added" to the set of inputs.
	spend2ndLevel bool

	// sweepHtlc tests that the HTLC output is swept using the revocation
	// path in a separate tx.
	sweepHtlc bool

	// sendFinalConf informs the test to send a confirmation for the justice
	// transaction before asserting the arbiter is cleaned up.
	sendFinalConf bool

	// whenNonZeroInputs is called after spending an input but there are
	// further inputs to spend in the test.
	whenNonZeroInputs publAssertion

	// whenZeroInputs is called after spending an input but there are no
	// further inputs to spend in the test.
	whenZeroInputs publAssertion
}

type spendTxs struct {
	commitSpendTx    *wire.MsgTx
	htlc2ndLevlTx    *wire.MsgTx
	htlc2ndLevlSpend *wire.MsgTx
	htlcSweep        *wire.MsgTx
}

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

var breachTests = []breachTest{
	{
		name:          "all spends",
		spend2ndLevel: true,
		whenNonZeroInputs: func(t *testing.T,
			inputs map[wire.OutPoint]struct{},
			publTx chan *wire.MsgTx, _ chainhash.Hash) *wire.MsgTx {

			var tx *wire.MsgTx
			select {
			case tx = <-publTx:
			case <-time.After(5 * time.Second):
				t.Fatalf("tx was not published")
			}

			// The justice transaction should have the same number
			// of inputs as we are tracking in the test.
			if len(tx.TxIn) != len(inputs) {
				t.Fatalf("expected justice txn to have %d "+
					"inputs, found %d", len(inputs),
					len(tx.TxIn))
			}

			// Ensure that each input exists on the justice
			// transaction.
			for in := range inputs {
				findInputIndex(t, in, tx)
			}

			return tx
		},
		whenZeroInputs: func(t *testing.T,
			inputs map[wire.OutPoint]struct{},
			publTx chan *wire.MsgTx, _ chainhash.Hash) *wire.MsgTx {

			// Sanity check to ensure the brar doesn't try to
			// broadcast another sweep, since all outputs have been
			// spent externally.
			select {
			case <-publTx:
				t.Fatalf("tx published unexpectedly")
			case <-time.After(50 * time.Millisecond):
			}

			return nil
		},
	},
	{
		name:          "commit spends, second level sweep",
		spend2ndLevel: false,
		sendFinalConf: true,
		whenNonZeroInputs: func(t *testing.T,
			inputs map[wire.OutPoint]struct{},
			publTx chan *wire.MsgTx, _ chainhash.Hash) *wire.MsgTx {

			var tx *wire.MsgTx
			select {
			case tx = <-publTx:
			case <-time.After(5 * time.Second):
				t.Fatalf("tx was not published")
			}

			// The justice transaction should have the same number
			// of inputs as we are tracking in the test.
			if len(tx.TxIn) != len(inputs) {
				t.Fatalf("expected justice txn to have %d "+
					"inputs, found %d", len(inputs),
					len(tx.TxIn))
			}

			// Ensure that each input exists on the justice
			// transaction.
			for in := range inputs {
				findInputIndex(t, in, tx)
			}

			return tx
		},
		whenZeroInputs: func(t *testing.T,
			inputs map[wire.OutPoint]struct{},
			publTx chan *wire.MsgTx,
			htlc2ndLevlTxHash chainhash.Hash) *wire.MsgTx {

			// Now a transaction attempting to spend from the second
			// level tx should be published instead. Let this
			// publish succeed by setting the publishing error to
			// nil.
			var tx *wire.MsgTx
			select {
			case tx = <-publTx:
			case <-time.After(5 * time.Second):
				t.Fatalf("tx was not published")
			}

			// The commitment outputs should be gone, and there
			// should only be a single htlc spend.
			if len(tx.TxIn) != 1 {
				t.Fatalf("expect 1 htlc output, found %d "+
					"outputs", len(tx.TxIn))
			}

			// The remaining TxIn  previously attempting to spend
			// the HTLC outpoint should now be spending from the
			// second level tx.
			//
			// NOTE: Commitment outputs and htlc sweeps are spent
			// with a different transactions (and thus txids),
			// ensuring we aren't mistaking this for a different
			// output type.
			onlyInput := tx.TxIn[0].PreviousOutPoint.Hash
			if onlyInput != htlc2ndLevlTxHash {
				t.Fatalf("tx not attempting to spend second "+
					"level tx, %v", tx.TxIn[0])
			}

			return tx
		},
	},
	{ // nolint: dupl
		// Test that if the HTLC output is swept via the revoke path
		// (by us) in a separate tx, it will be handled correctly.
		name:      "sweep htlc",
		sweepHtlc: true,
		whenNonZeroInputs: func(t *testing.T,
			inputs map[wire.OutPoint]struct{},
			publTx chan *wire.MsgTx, _ chainhash.Hash) *wire.MsgTx {

			var tx *wire.MsgTx
			select {
			case tx = <-publTx:
			case <-time.After(5 * time.Second):
				t.Fatalf("tx was not published")
			}

			// The justice transaction should have the same number
			// of inputs as we are tracking in the test.
			if len(tx.TxIn) != len(inputs) {
				t.Fatalf("expected justice txn to have %d "+
					"inputs, found %d", len(inputs),
					len(tx.TxIn))
			}

			// Ensure that each input exists on the justice
			// transaction.
			for in := range inputs {
				findInputIndex(t, in, tx)
			}

			return tx
		},
		whenZeroInputs: func(t *testing.T,
			inputs map[wire.OutPoint]struct{},
			publTx chan *wire.MsgTx, _ chainhash.Hash) *wire.MsgTx {

			// Sanity check to ensure the brar doesn't try to
			// broadcast another sweep, since all outputs have been
			// spent externally.
			select {
			case <-publTx:
				t.Fatalf("tx published unexpectedly")
			case <-time.After(50 * time.Millisecond):
			}

			return nil
		},
	},
}

// TestBreachSpends checks the behavior of the breach arbiter in response to
// spend events on a channels outputs by asserting that it properly removes or
// modifies the inputs from the justice txn.
func TestBreachSpends(t *testing.T) {
	for _, test := range breachTests {
		tc := test
		t.Run(tc.name, func(t *testing.T) {
			testBreachSpends(t, tc)
		})
	}
}

func testBreachSpends(t *testing.T, test breachTest) {
	brar, alice, _, bobClose, contractBreaches := initBreachedState(t)

	var (
		height       = bobClose.ChanSnapshot.CommitHeight
		forceCloseTx = bobClose.CloseTx
		chanPoint    = alice.ChannelPoint()
		publTx       = make(chan *wire.MsgTx)
		publErr      error
		publMtx      sync.Mutex
	)

	// Make PublishTransaction always return ErrDoubleSpend to begin with.
	publErr = lnwallet.ErrDoubleSpend
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		publMtx.Lock()
		err := publErr
		publMtx.Unlock()

		select {
		case publTx <- tx:
		case <-brar.quit:
			return fmt.Errorf("brar quit")
		}

		return err
	}

	// Notify the breach arbiter about the breach.
	retribution, err := lnwallet.NewBreachRetribution(
		alice.State(), height, 1, forceCloseTx,
		fn.Some[lnwallet.AuxLeafStore](&lnwallet.MockAuxLeafStore{}),
		fn.Some[lnwallet.AuxContractResolver](
			&lnwallet.MockAuxContractResolver{},
		),
		fn.None[lnwallet.AuxSigner](),
	)
	require.NoError(t, err, "unable to create breach retribution")

	processACK := make(chan error)
	breach := &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: retribution,
	}
	select {
	case contractBreaches <- breach:
	case <-time.After(15 * time.Second):
		require.FailNow(t, "breach not delivered")
	}

	// We'll also wait to consume the ACK back from the breach arbiter.
	select {
	case err := <-processACK:
		require.NoError(t, err)
	case <-time.After(time.Second * 15):
		require.FailNow(t, "breach arbiter didn't send ack back")
	}

	state := alice.State()
	err = state.CloseChannel(&channeldb.ChannelCloseSummary{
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
	})
	require.NoError(t, err, "unable to close channel")

	// After exiting, the breach arbiter should have persisted the
	// retribution information and the channel should be shown as pending
	// force closed.
	assertArbiterBreach(t, brar, &chanPoint)

	// Assert that the database sees the channel as pending close, otherwise
	// the breach arbiter won't be able to fully close it.
	assertPendingClosed(t, alice)

	// Notify that the breaching transaction is confirmed, to trigger the
	// retribution logic.
	require.IsType(t, (*mock.SpendNotifier)(nil), brar.cfg.Notifier)
	notifier, _ := brar.cfg.Notifier.(*mock.SpendNotifier)

	select {
	case notifier.ConfChan <- &chainntnfs.TxConfirmation{}:
	case <-time.After(15 * time.Second):
		require.FailNow(t, "conf not delivered")
	}

	// The breach arbiter should attempt to sweep all outputs on the
	// breached commitment. We'll pretend that the HTLC output has been
	// spent by the channel counter party's second level tx already.
	var tx *wire.MsgTx
	select {
	case tx = <-publTx:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "tx was not published")
	}

	// All outputs should initially spend from the force closed txn.
	forceTxID := forceCloseTx.TxHash()
	for _, txIn := range tx.TxIn {
		require.Equal(t, forceTxID, txIn.PreviousOutPoint.Hash)
	}

	localOutpoint := retribution.LocalOutpoint
	remoteOutpoint := retribution.RemoteOutpoint
	htlcOutpoint := retribution.HtlcRetributions[0].OutPoint

	spendTxs, err := getSpendTransactions(
		brar.cfg.Signer, &chanPoint, retribution,
	)
	require.NoError(t, err)

	// Construct a map from outpoint on the force close to the transaction
	// we want it to be spent by. As the test progresses, this map will be
	// updated to contain only the set of commitment or second level
	// outpoints that remain to be spent.
	spentBy := map[wire.OutPoint]*wire.MsgTx{
		htlcOutpoint:   spendTxs.htlc2ndLevlTx,
		localOutpoint:  spendTxs.commitSpendTx,
		remoteOutpoint: spendTxs.commitSpendTx,
	}

	// We also keep a map of those remaining outputs we expect the
	// BreachArbitrator to try and sweep.
	inputsToSweep := map[wire.OutPoint]struct{}{
		htlcOutpoint:   {},
		localOutpoint:  {},
		remoteOutpoint: {},
	}

	htlc2ndLevlTx := spendTxs.htlc2ndLevlTx
	htlcSpendTx := spendTxs.htlc2ndLevlSpend

	// If the test is checking sweep of the HTLC directly without the
	// second level, insert the sweep tx instead.
	if test.sweepHtlc {
		spentBy[htlcOutpoint] = spendTxs.htlcSweep
	}

	// Until no more inputs to spend remain, deliver the spend events and
	// process the assertions prescribed by the test case.
	var justiceTx *wire.MsgTx
	for len(spentBy) > 0 {
		var (
			op      wire.OutPoint
			spendTx *wire.MsgTx
		)

		// Pick an outpoint at random from the set of inputs.
		for op, spendTx = range spentBy {
			delete(spentBy, op)
			break
		}

		// Deliver the spend notification for the chosen transaction.
		notifier.Spend(&op, 2, spendTx)

		// Since the remote just swept this input, we expect our next
		// justice transaction to not include them.
		delete(inputsToSweep, op)

		// If this is the second-level spend, we must add the new
		// outpoint to our expected sweeps.
		spendTxID := spendTx.TxHash()
		if spendTxID == htlc2ndLevlTx.TxHash() {
			// Create the second level outpoint that will
			// be spent, the index is always zero for these
			// 1-in-1-out txns.
			spendOp := wire.OutPoint{Hash: spendTxID}
			inputsToSweep[spendOp] = struct{}{}

			// When the second layer transfer is detected, add back
			// the outpoint of the second layer tx so that we can
			// spend it again. Only do so if the test requests this
			// behavior.
			if test.spend2ndLevel {
				spentBy[spendOp] = htlcSpendTx
			}
		}

		if len(spentBy) > 0 {
			justiceTx = test.whenNonZeroInputs(
				t, inputsToSweep, publTx,
				htlc2ndLevlTx.TxHash(),
			)
		} else {
			// Reset the publishing error so that any publication,
			// made by the breach arbiter, if any, will succeed.
			publMtx.Lock()
			publErr = nil
			publMtx.Unlock()
			justiceTx = test.whenZeroInputs(t, inputsToSweep,
				publTx, htlc2ndLevlTx.TxHash())
		}
	}

	// Deliver confirmation of sweep if the test expects it. Since we are
	// looking for the final justice tx to confirme, we deliver a spend of
	// all its inputs.
	if test.sendFinalConf {
		for _, txin := range justiceTx.TxIn {
			op := txin.PreviousOutPoint
			notifier.Spend(&op, 3, justiceTx)
		}
	}

	// Assert that the channel is fully resolved.
	assertBrarCleanup(
		t, brar, &chanPoint, testChannelStateDB(t, alice.State()),
	)
}

// TestBreachDelayedJusticeConfirmation tests that the breach arbiter will
// "split" the justice tx in case the first justice tx doesn't confirm within
// a reasonable time.
func TestBreachDelayedJusticeConfirmation(t *testing.T) {
	brar, alice, _, bobClose, contractBreaches := initBreachedState(t)

	var (
		height       = bobClose.ChanSnapshot.CommitHeight
		blockHeight  = int32(10)
		forceCloseTx = bobClose.CloseTx
		chanPoint    = alice.ChannelPoint()
		publTx       = make(chan *wire.MsgTx)
	)

	// Make PublishTransaction always return succeed.
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		select {
		case publTx <- tx:
		case <-brar.quit:
			return fmt.Errorf("brar quit")
		}

		return nil
	}

	// Notify the breach arbiter about the breach.
	retribution, err := lnwallet.NewBreachRetribution(
		alice.State(), height, uint32(blockHeight), forceCloseTx,
		fn.Some[lnwallet.AuxLeafStore](&lnwallet.MockAuxLeafStore{}),
		fn.Some[lnwallet.AuxContractResolver](
			&lnwallet.MockAuxContractResolver{},
		),
		fn.None[lnwallet.AuxSigner](),
	)
	require.NoError(t, err, "unable to create breach retribution")

	processACK := make(chan error, 1)
	breach := &ContractBreachEvent{
		ChanPoint: chanPoint,
		ProcessACK: func(brarErr error) {
			processACK <- brarErr
		},
		BreachRetribution: retribution,
	}

	select {
	case contractBreaches <- breach:
	case <-time.After(defaultTimeout):
		require.FailNow(t, "breach not delivered")
	}

	// We'll also wait to consume the ACK back from the breach arbiter.
	select {
	case err := <-processACK:
		require.NoError(t, err, "handoff failed")
	case <-time.After(defaultTimeout):
		require.FailNow(t, "breach arbiter didn't send ack back")
	}

	state := alice.State()
	err = state.CloseChannel(&channeldb.ChannelCloseSummary{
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
	})
	require.NoError(t, err, "unable to close channel")

	// After exiting, the breach arbiter should have persisted the
	// retribution information and the channel should be shown as pending
	// force closed.
	assertArbiterBreach(t, brar, &chanPoint)

	// Assert that the database sees the channel as pending close, otherwise
	// the breach arbiter won't be able to fully close it.
	assertPendingClosed(t, alice)

	// Notify that the breaching transaction is confirmed, to trigger the
	// retribution logic.
	require.IsType(t, &mock.SpendNotifier{}, brar.cfg.Notifier)
	notifier, _ := brar.cfg.Notifier.(*mock.SpendNotifier)

	select {
	case notifier.ConfChan <- &chainntnfs.TxConfirmation{}:
	case <-time.After(defaultTimeout):
		require.FailNow(t, "conf not delivered")
	}

	// The breach arbiter should attempt to sweep all outputs on the
	// breached commitment.
	var justiceTx *wire.MsgTx
	select {
	case justiceTx = <-publTx:
	case <-time.After(defaultTimeout):
		require.FailNow(t, "tx was not published")
	}

	require.Len(t, justiceTx.TxIn, 3)

	// All outputs should initially spend from the force closed txn.
	forceTxID := forceCloseTx.TxHash()
	for _, txIn := range justiceTx.TxIn {
		require.Equal(t, forceTxID, txIn.PreviousOutPoint.Hash)
	}

	// Now we'll pretend some blocks pass without the justice tx
	// confirming. A short CSV delay advances the split so the commitment
	// claim reaches its fee ceiling before the revoked path becomes valid.
	splitOffset := uint32(blocksPassedSplitPublish)
	deadlineOffset := retribution.RemoteDelay - justiceDeadlineMargin
	if deadlineOffset < splitOffset {
		splitOffset = deadlineOffset
	}
	const pollInterval = 500 * time.Millisecond
	for i := range splitOffset {
		notifier.EpochChan <- &chainntnfs.BlockEpoch{
			Height: blockHeight + int32(i),
		}

		// On every epoch, check that no new tx is published.
		select {
		case <-publTx:
			require.FailNow(t, "tx was published")
		case <-time.After(pollInterval):
		}
	}

	// Now mine another block without the justice tx confirming. This
	// should lead to the BreachArbitrator publishing the split justice tx
	// variants.
	notifier.EpochChan <- &chainntnfs.BlockEpoch{
		Height: blockHeight + int32(splitOffset),
	}

	var (
		splits   []*wire.MsgTx
		spending = make(map[wire.OutPoint]struct{})
		maxIndex = uint32(len(forceCloseTx.TxOut)) - 1
	)
	for range 2 {
		var tx *wire.MsgTx
		select {
		case tx = <-publTx:
			splits = append(splits, tx)

		case <-time.After(defaultTimeout):
			require.FailNow(t, "tx not published")
		}

		// Check that every input is from the breached tx and that
		// there are no duplicates.
		for _, in := range tx.TxIn {
			op := in.PreviousOutPoint
			_, ok := spending[op]
			require.False(t, ok, "already spent")

			require.Equal(t, forceTxID, op.Hash)
			require.LessOrEqual(t, op.Index, maxIndex)

			spending[op] = struct{}{}
		}
	}

	// All the inputs from the original justice transaction should have
	// been spent by the 2 splits.
	require.Len(t, spending, len(justiceTx.TxIn))
	require.Len(t, splits, 2)

	txFee := func(tx *wire.MsgTx) btcutil.Amount {
		var inputValue, outputValue btcutil.Amount
		for _, txIn := range tx.TxIn {
			index := txIn.PreviousOutPoint.Index
			output := forceCloseTx.TxOut[index]
			inputValue += btcutil.Amount(
				output.Value,
			)
		}
		for _, txOut := range tx.TxOut {
			outputValue += btcutil.Amount(txOut.Value)
		}

		return inputValue - outputValue
	}

	// The commitment-family split must replace the accepted aggregate, not
	// merely pay a higher rate on a smaller transaction.
	replacementWeight := lntypes.WeightUnit(
		blockchain.GetTransactionWeight(btcutil.NewTx(splits[0])),
	)
	minReplacementFee := txFee(justiceTx) +
		chainfee.FeePerKwFloor.FeeForWeightRoundUp(replacementWeight)
	require.GreaterOrEqual(t, txFee(splits[0]), minReplacementFee)
	for _, txIn := range splits[0].TxIn {
		require.Less(t, txIn.Sequence, wire.MaxTxInSequenceNum-1)
	}
	commitBudget := calculateBudget(
		btcutil.Amount(retribution.RemoteOutputSignDesc.Output.Value),
		brar.cfg.Budget.DeadlineHTLCRatio,
		brar.cfg.Budget.DeadlineHTLC,
	)
	require.LessOrEqual(
		t, txFee(splits[0])-txFee(justiceTx), commitBudget,
	)

	// Notify that the first split confirm, making the breach arbiter
	// publish another TX with the remaining inputs.
	for _, in := range splits[0].TxIn {
		op := &in.PreviousOutPoint
		notifier.Spend(op, blockHeight+5, splits[0])
	}

	select {
	// The published tx should spend the same inputs as our second split.
	case tx := <-publTx:
		require.Len(t, tx.TxIn, len(splits[1].TxIn))
		for i := range tx.TxIn {
			require.Equal(
				t, tx.TxIn[i].PreviousOutPoint,
				splits[1].TxIn[i].PreviousOutPoint,
			)
		}

	case <-time.After(defaultTimeout):
		require.FailNow(t, "tx not published")
	}

	// Finally notify that the second split confirms, making the breach
	// arbiter clean up since all inputs have been swept.
	for _, in := range splits[1].TxIn {
		op := &in.PreviousOutPoint
		notifier.Spend(op, blockHeight+6, splits[1])
	}

	// Assert that the channel is fully resolved.
	assertBrarCleanup(
		t, brar, &chanPoint, testChannelStateDB(t, alice.State()),
	)
}

// TestJusticeFeeRate verifies that deadline progression does not depend on a
// changing estimator and remains bounded by both the fee budget and operator
// maximum.
func TestJusticeFeeRate(t *testing.T) {
	t.Parallel()

	const (
		startRate = chainfee.SatPerKWeight(1_000)
		maxRate   = chainfee.SatPerKWeight(5_000)
		weight    = lntypes.WeightUnit(1_000)
	)

	arbiter := &BreachArbitrator{cfg: &BreachConfig{
		Estimator:  chainfee.NewStaticEstimator(startRate, 0),
		MaxFeeRate: maxRate,
	}}
	budget := maxRate.FeeForWeight(weight)

	atStart, err := arbiter.justiceFeeRate(
		100, 100, 10, budget, weight, 0,
	)
	require.NoError(t, err)
	atMiddle, err := arbiter.justiceFeeRate(
		100, 104, 10, budget, weight, 0,
	)
	require.NoError(t, err)
	atDeadline, err := arbiter.justiceFeeRate(
		100, 109, 10, budget, weight, 0,
	)
	require.NoError(t, err)

	require.Equal(t, startRate, atStart)
	require.Greater(t, atMiddle, atStart)
	require.Less(t, atMiddle, atDeadline)
	require.Equal(t, maxRate, atDeadline)

	// A replacement must also clear the prior absolute fee plus relay fee.
	replacement, err := arbiter.justiceFeeRate(
		100, 100, 10, budget, weight, 2_000,
	)
	require.NoError(t, err)
	require.Greater(
		t, replacement.FeeForWeight(weight), btcutil.Amount(2_000),
	)

	nextScheduled, err := arbiter.justiceFeeRate(
		100, 105, 10, budget, weight, 0,
	)
	require.NoError(t, err)
	nextReplacement, err := arbiter.justiceFeeRate(
		100, 105, 10, budget, weight,
		atMiddle.FeeForWeight(weight),
	)
	require.NoError(t, err)
	require.Equal(t, nextScheduled, nextReplacement)
}

// TestDeadlineJusticeUsesPersistedBreachHeight verifies that a restored
// commitment claim follows the original confirmation height even though the
// legacy breached-output encoding does not carry its runtime height hint.
func TestDeadlineJusticeUsesPersistedBreachHeight(t *testing.T) {
	t.Parallel()

	brar, _, _, _, _ := initBreachedState(t)
	const (
		startRate = chainfee.SatPerKWeight(1_000)
		maxRate   = chainfee.SatPerKWeight(5_000)
	)
	brar.cfg.Estimator = chainfee.NewStaticEstimator(startRate, 0)
	brar.cfg.MaxFeeRate = maxRate

	remote := breachedOutputs[2]
	alicePriv, alicePub := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	remote.signDesc.KeyDesc.PubKey = alicePub
	remote.signDesc.DoubleTweak = alicePriv
	remote.outpoint.Index = 8000
	remote.confHeight = 0
	info := &retributionInfo{
		breachHeight:    100,
		remoteDelay:     10,
		breachedOutputs: []breachedOutput{remote},
	}
	sweepAddr := fn.None[lnwallet.AddrWithKey]()
	txs := brar.createDeadlineJusticeTxs(
		info, &sweepAddr, 104, info.remoteDelay,
		make(map[wire.OutPoint]justiceFeeRecord),
	)
	require.NotNil(t, txs.spendCommitOuts)

	tx := txs.spendCommitOuts
	actualWeight := lntypes.WeightUnit(
		blockchain.GetTransactionWeight(btcutil.NewTx(tx.justiceTx)),
	)
	require.Less(t, tx.fee, maxRate.FeeForWeight(actualWeight))
}

// TestBudgetedJusticeTxEnforcesFinalBounds verifies that auxiliary output
// weight and the final signed witness cannot exceed the configured rate, and
// that an impossible replacement floor retains the older candidate.
func TestBudgetedJusticeTxEnforcesFinalBounds(t *testing.T) {
	t.Parallel()

	brar, _, _, _, _ := initBreachedState(t)
	const maxRate = chainfee.SatPerKWeight(5_000)
	brar.cfg.MaxFeeRate = maxRate

	auxSweeper := &justiceTestAuxSweeper{output: sweep.SweepOutput{
		TxOut: wire.TxOut{
			Value:    1_000,
			PkScript: bytes.Repeat([]byte{0x51}, input.P2TRSize),
		},
		IsExtra: true,
	}}
	brar.cfg.AuxSweeper = fn.Some[sweep.AuxSweeper](auxSweeper)

	remote := breachedOutputs[2]
	alicePriv, alicePub := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	remote.signDesc.KeyDesc.PubKey = alicePub
	remote.signDesc.DoubleTweak = alicePriv
	remote.outpoint.Index = 8001
	remote.signDesc.Output = &wire.TxOut{
		Value:    1_000_000,
		PkScript: bytes.Clone(remote.signDesc.Output.PkScript),
	}
	remote.amt = 1_000_000
	sweepAddr := fn.None[lnwallet.AddrWithKey]()
	tx, replaces, err := brar.createBudgetedJusticeTx(
		12_500, 1_000_000, 0, &sweepAddr, &remote,
	)
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.True(t, replaces)

	actualWeight := lntypes.WeightUnit(
		blockchain.GetTransactionWeight(btcutil.NewTx(tx.justiceTx)),
	)
	feeCap := maxRate.FeeForWeight(actualWeight)
	require.LessOrEqual(t, tx.fee, feeCap)

	sweepAddr = fn.None[lnwallet.AddrWithKey]()
	tx, replaces, err = brar.createBudgetedJusticeTx(
		maxRate, 1_000_000, feeCap, &sweepAddr, &remote,
	)
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.False(t, replaces)
	actualWeight = lntypes.WeightUnit(
		blockchain.GetTransactionWeight(btcutil.NewTx(tx.justiceTx)),
	)
	require.LessOrEqual(t, tx.fee, maxRate.FeeForWeight(actualWeight))

	// If an assumed aggregate conflict cannot be replaced, retain the
	// highest standalone candidate the smaller input can actually fund.
	brar.cfg.AuxSweeper = fn.None[sweep.AuxSweeper]()
	brar.cfg.MaxFeeRate = 250_000
	remote.signDesc.Output.Value = 20_000
	remote.amt = 20_000
	sweepAddr = fn.None[lnwallet.AddrWithKey]()
	staticTx, err := brar.createSweepTxWithSweepAddr(
		12_500, &sweepAddr, &remote,
	)
	require.NoError(t, err)
	require.NotNil(t, staticTx)

	sweepAddr = fn.None[lnwallet.AddrWithKey]()
	tx, replaces, err = brar.createBudgetedJusticeTx(
		250_000, 1_000_000, 100_000, &sweepAddr, &remote,
	)
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.False(t, replaces)
	require.Greater(t, tx.fee, staticTx.fee)

	brar.cfg.AuxSweeper = fn.Some[sweep.AuxSweeper](auxSweeper)
	sweepAddr = fn.None[lnwallet.AddrWithKey]()
	staticTx, err = brar.createSweepTxWithSweepAddr(
		12_500, &sweepAddr, &remote,
	)
	require.NoError(t, err)
	require.NotNil(t, staticTx)

	sweepAddr = fn.None[lnwallet.AddrWithKey]()
	tx, replaces, err = brar.createBudgetedJusticeTx(
		250_000, 1_000_000, 100_000, &sweepAddr, &remote,
	)
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.False(t, replaces)
	require.Greater(t, tx.fee, staticTx.fee)
}

// TestDeadlineJusticeKeepsIndependentSuccess verifies that an auxiliary error
// for one second-level claim cannot discard a valid commitment candidate or
// advance its record without returning the candidate to the worker.
func TestDeadlineJusticeKeepsIndependentSuccess(t *testing.T) {
	t.Parallel()

	brar, _, _, _, _ := initBreachedState(t)
	brar.cfg.MaxFeeRate = 5_000
	brar.cfg.Estimator = chainfee.NewStaticEstimator(1_000, 0)

	alicePriv, alicePub := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	remote := breachedOutputs[2]
	remote.outpoint.Index = 8004
	remote.signDesc.KeyDesc.PubKey = alicePub
	remote.signDesc.DoubleTweak = alicePriv
	remote.confHeight = 100

	secondLevel := remote
	secondLevel.outpoint.Index = 8005
	secondLevel.witnessType = input.HtlcSecondLevelRevoke
	secondLevel.confHeight = 101

	auxSweeper := &justiceTestAuxSweeper{
		output: sweep.SweepOutput{TxOut: wire.TxOut{
			Value:    1_000,
			PkScript: bytes.Repeat([]byte{0x51}, input.P2TRSize),
		}},
		failOutpoint: &secondLevel.outpoint,
	}
	brar.cfg.AuxSweeper = fn.Some[sweep.AuxSweeper](auxSweeper)

	info := &retributionInfo{
		breachHeight:    100,
		remoteDelay:     10,
		breachedOutputs: []breachedOutput{remote, secondLevel},
	}
	feeRecords := make(map[wire.OutPoint]justiceFeeRecord)
	sweepAddr := fn.None[lnwallet.AddrWithKey]()
	txs := brar.createDeadlineJusticeTxs(
		info, &sweepAddr, 104, info.remoteDelay, feeRecords,
	)

	require.NotNil(t, txs.spendCommitOuts)
	require.Empty(t, txs.spendSecondLevelHTLCs)
	require.Equal(
		t, txs.spendCommitOuts.fee,
		feeRecords[remote.outpoint].conflict,
	)
	require.Zero(t, feeRecords[secondLevel.outpoint].conflict)
}

// TestMergeSecondLevelJusticeTxs verifies that rebuilding one second-level
// claim cannot discard another claim's viable cached transaction.
func TestMergeSecondLevelJusticeTxs(t *testing.T) {
	t.Parallel()

	first := breachedOutputs[2]
	first.outpoint.Index = 8002
	first.witnessType = input.HtlcSecondLevelRevoke
	second := breachedOutputs[2]
	second.outpoint.Index = 8003
	second.witnessType = input.HtlcSecondLevelRevoke

	oldFirst := &justiceTxCtx{inputs: []input.Input{&first}, fee: 1}
	oldSecond := &justiceTxCtx{inputs: []input.Input{&second}, fee: 2}
	newFirst := &justiceTxCtx{inputs: []input.Input{&first}, fee: 3}

	merged := mergeSecondLevelJusticeTxs(
		[]*justiceTxCtx{oldFirst, oldSecond},
		[]*justiceTxCtx{newFirst},
	)
	require.Equal(t, []*justiceTxCtx{newFirst, oldSecond}, merged)
}

// TestBreachDeferredJusticeOutputReconsideredAfterRestart verifies that a
// restored breach worker keeps its spend and block watches active when every
// remaining HTLC is uneconomical, and publishes the claim once a lower fee
// makes it economical.
func TestBreachDeferredJusticeOutputReconsideredAfterRestart(t *testing.T) {
	brar, alice, _, bobClose, contractBreaches := initBreachedState(t)
	channelDB := testChannelStateDB(t, alice.State()).GetParentDB()

	const (
		highFeeRate = chainfee.SatPerKWeight(12_500)
		lowFeeRate  = chainfee.SatPerKWeight(253)
	)
	estimator := &chainfee.MockEstimator{}
	highFeeCalls := make(chan struct{}, 2)
	estimator.On("EstimateFeePerKW", uint32(justiceTxConfTarget)).
		Return(highFeeRate, nil).Twice().
		Run(func(_ testifymock.Arguments) {
			highFeeCalls <- struct{}{}
		})
	estimator.On("EstimateFeePerKW", uint32(justiceTxConfTarget)).
		Return(lowFeeRate, nil).Once()

	published := make(chan *wire.MsgTx, 3)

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
	require.Len(t, retribution.HtlcRetributions, 1)
	require.NotNil(t, retribution.RemoteOutputSignDesc)

	// Keep one commitment output so the first transaction can confirm,
	// then leave only an HTLC that is uneconomical at the high fee rate.
	retribution.LocalOutputSignDesc = nil
	htlcRetribution := &retribution.HtlcRetributions[0]
	htlcRetribution.SignDesc.Output.Value = 1000
	forceCloseTx.TxOut[htlcRetribution.OutPoint.Index].Value = 1000

	// The amount change alters the commitment transaction hash, so update
	// every retribution outpoint to continue describing the actual fixture.
	breachHash := forceCloseTx.TxHash()
	retribution.BreachTxHash = breachHash
	retribution.RemoteOutpoint.Hash = breachHash
	htlcRetribution.OutPoint.Hash = breachHash
	expectedRetInfo := newRetributionInfo(&chanPoint, retribution)
	var expectedHtlc *breachedOutput
	for i := range expectedRetInfo.breachedOutputs {
		output := &expectedRetInfo.breachedOutputs[i]
		if output.outpoint == htlcRetribution.OutPoint {
			expectedHtlc = output
			break
		}
	}
	require.NotNil(t, expectedHtlc)
	_, lowFeeWeight := selectJusticeInputs(lowFeeRate, expectedHtlc)
	expectedLowFee := lowFeeRate.FeeForWeight(lowFeeWeight)

	assertJusticeSpend := func(tx *wire.MsgTx, op wire.OutPoint) {
		t.Helper()
		require.Len(t, tx.TxIn, 1)
		require.Equal(t, op, tx.TxIn[0].PreviousOutPoint)

		prevOut := forceCloseTx.TxOut[op.Index]
		prevOutFetcher := txscript.NewCannedPrevOutputFetcher(
			prevOut.PkScript, prevOut.Value,
		)
		hashCache := txscript.NewTxSigHashes(tx, prevOutFetcher)
		vm, err := txscript.NewEngine(
			prevOut.PkScript, tx, 0, txscript.StandardVerifyFlags,
			nil, hashCache, prevOut.Value, prevOutFetcher,
		)
		require.NoError(t, err)
		require.NoError(t, vm.Execute())
	}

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

	// Stop the original arbiter before confirmation, then restore the
	// persisted retribution through the normal startup path.
	require.NoError(t, brar.Stop())
	brar, err = createTestArbiter(
		t, make(chan *ContractBreachEvent), channelDB,
	)
	require.NoError(t, err)
	brar.cfg.Estimator = estimator
	brar.cfg.PublishTransaction = func(tx *wire.MsgTx, _ string) error {
		published <- tx

		return nil
	}

	notifier := brar.cfg.Notifier.(*mock.SpendNotifier)
	notifier.ConfChan <- &chainntnfs.TxConfirmation{}

	var firstTx *wire.MsgTx
	select {
	case firstTx = <-published:
	case <-time.After(defaultTimeout):
		t.Fatal("initial justice transaction was not published")
	}
	assertJusticeSpend(firstTx, retribution.RemoteOutpoint)
	select {
	case <-highFeeCalls:
	case <-time.After(defaultTimeout):
		t.Fatal("initial fee estimate was not observed")
	}

	remoteSpend := &wire.MsgTx{
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: retribution.RemoteOutpoint,
		}},
		TxOut: []*wire.TxOut{{Value: 1}},
	}
	notifier.Spend(&retribution.RemoteOutpoint, 2, remoteSpend)

	// Wait for the worker to rebuild after the commitment spend. Once the
	// second high-fee estimate returns, any incorrect publication would
	// already be buffered in published.
	select {
	case <-highFeeCalls:
	case <-time.After(defaultTimeout):
		t.Fatal("high-fee justice rebuild was not observed")
	}

	// The only remaining HTLC is deferred rather than producing an invalid
	// transaction or terminating the breach worker.
	select {
	case tx := <-published:
		require.FailNowf(t, "unexpected test result",
			"unexpected high-fee transaction published: %v", tx)
	default:
	}

	select {
	case notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: 2}:
	case <-time.After(defaultTimeout):
		t.Fatal("breach worker did not receive the retry epoch")
	}

	select {
	case tx := <-published:
		assertJusticeSpend(tx, htlcRetribution.OutPoint)
		var outputValue btcutil.Amount
		for _, txOut := range tx.TxOut {
			outputValue += btcutil.Amount(txOut.Value)
		}
		htlcOutput := forceCloseTx.TxOut[htlcRetribution.OutPoint.Index]
		actualFee := btcutil.Amount(
			htlcOutput.Value,
		) - outputValue
		require.Equal(t, expectedLowFee, actualFee)
	case <-time.After(defaultTimeout):
		t.Fatal("deferred HTLC was not reconsidered")
	}
	require.Zero(t, len(published))

	estimator.AssertExpectations(t)
}

// findInputIndex returns the index of the input that spends from the given
// outpoint. This method fails if the outpoint is not found.
func findInputIndex(t *testing.T, op wire.OutPoint, tx *wire.MsgTx) int {
	t.Helper()

	inputIdx := -1
	for i, txIn := range tx.TxIn {
		if txIn.PreviousOutPoint == op {
			inputIdx = i
		}
	}
	if inputIdx == -1 {
		t.Fatalf("input %v in not found", op)
	}

	return inputIdx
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
// store, so that controlled failures can be tested.
func createTestArbiter(t *testing.T, contractBreaches chan *ContractBreachEvent,
	db *channeldb.DB) (*BreachArbitrator, error) {

	// Create a failing retribution store, that wraps a normal one.
	store := newFailingRetributionStore(func() RetributionStorer {
		return NewRetributionStore(db)
	})

	aliceKeyPriv, _ := btcec.PrivKeyFromBytes(channels.AlicesPrivKey)
	signer := input.NewMockSigner([]*btcec.PrivateKey{aliceKeyPriv}, nil)

	// Assemble our test arbiter.
	notifier := mock.MakeMockSpendNotifier()
	ba := NewBreachArbitrator(&BreachConfig{
		CloseLink: func(_ *wire.OutPoint, _ ChannelCloseType) {},
		DB:        db.ChannelStateDB(),
		Estimator: chainfee.NewStaticEstimator(12500, 0),
		GenSweepScript: func() fn.Result[lnwallet.AddrWithKey] {
			return fn.Ok(lnwallet.AddrWithKey{})
		},
		ContractBreaches: contractBreaches,
		Signer:           signer,
		Notifier:         notifier,
		PublishTransaction: func(_ *wire.MsgTx, _ string) error {
			return nil
		},
		Store:      store,
		MaxFeeRate: sweep.DefaultMaxFeeRate.FeePerKWeight(),
		Budget:     *DefaultBudgetConfig(),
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
	}})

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
	}})

	updateBreachInfo(breachInfo, []spend{{
		index: 0,
		detail: &chainntnfs.SpendDetail{
			SpendingTx:        &wire.MsgTx{TxIn: []*wire.TxIn{{}}},
			SpenderInputIndex: 0,
		},
	}})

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

	if sameUpdate {
		updateBreachInfo(breachInfo, []spend{conversion, removal})
	} else {
		updateBreachInfo(breachInfo, []spend{conversion})
		updateBreachInfo(breachInfo, []spend{removal})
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
