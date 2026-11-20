package invoicesrpc

import (
	"errors"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestParseAuxDataOrKeepRaw asserts that a failing aux data parser returns the
// untouched raw invoice without mutating shared records, while a successful
// parse returns the formatted clone.
func TestParseAuxDataOrKeepRaw(t *testing.T) {
	t.Parallel()

	newInvoice := func(records map[uint64][]byte) *lnrpc.Invoice {
		return &lnrpc.Invoice{
			AddIndex: 7,
			RHash:    []byte{1, 2, 3},
			Htlcs: []*lnrpc.InvoiceHTLC{
				{
					CustomRecords:     records,
					CustomChannelData: []byte("raw1"),
				},
				{CustomChannelData: []byte("raw2")},
			},
		}
	}

	// Two subscriber views can share the registry's custom-record map.
	sharedRecords := map[uint64][]byte{
		65536: {1, 2, 3},
	}
	firstView := newInvoice(sharedRecords)
	secondView := newInvoice(sharedRecords)

	// The parser mutates the first HTLC in place, then fails on the second.
	failing := func(m proto.Message) error {
		inv, ok := m.(*lnrpc.Invoice)
		require.True(t, ok)
		inv.Htlcs[0].CustomRecords[65536][0] = 9
		inv.Htlcs[0].CustomChannelData = []byte("formatted")

		return errors.New("malformed record")
	}
	parsed := ParseAuxDataOrKeepRaw(failing, firstView)
	require.Same(t, firstView, parsed)
	require.Equal(t, []byte{1, 2, 3}, sharedRecords[65536])
	require.Equal(
		t, []byte{1, 2, 3},
		secondView.Htlcs[0].CustomRecords[65536],
	)
	require.Equal(t, []byte("raw1"), parsed.Htlcs[0].CustomChannelData)

	// A successful parse returns the formatted clone and leaves the source
	// view untouched.
	succeeding := func(m proto.Message) error {
		inv, ok := m.(*lnrpc.Invoice)
		require.True(t, ok)
		inv.Htlcs[0].CustomChannelData = []byte("fmt")

		return nil
	}
	raw := newInvoice(map[uint64][]byte{65536: {4, 5, 6}})
	formatted := ParseAuxDataOrKeepRaw(succeeding, raw)
	require.NotSame(t, raw, formatted)
	require.Equal(t, []byte("fmt"), formatted.Htlcs[0].CustomChannelData)
	require.Equal(t, []byte("raw1"), raw.Htlcs[0].CustomChannelData)
}
