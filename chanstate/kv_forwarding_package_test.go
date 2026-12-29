package chanstate_test

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestCountFwdPkgs verifies that forwarding packages can be counted from the
// height buckets without loading their contents.
func TestCountFwdPkgs(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")
	shortChanID := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(shortChanID)

	countPkgs := func() (int, error) {
		var count int
		err := kvdb.View(db, func(tx kvdb.RTx) error {
			var err error
			count, err = packager.CountFwdPkgs(tx)

			return err
		}, func() {
			count = 0
		})

		return count, err
	}

	count, err := countPkgs()
	require.NoError(t, err)
	require.Zero(t, count)

	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		for height := uint64(1); height <= 3; height++ {
			pkg := chanstate.NewFwdPkg(
				shortChanID, height, nil, nil,
			)
			if err := packager.AddFwdPkg(tx, pkg); err != nil {
				return err
			}
		}

		return nil
	}, func() {})
	require.NoError(t, err)

	count, err = countPkgs()
	require.NoError(t, err)
	require.Equal(t, 3, count)

	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkg(tx, 2)
	}, func() {})
	require.NoError(t, err)

	count, err = countPkgs()
	require.NoError(t, err)
	require.Equal(t, 2, count)

	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.Wipe(tx)
	}, func() {})
	require.NoError(t, err)

	count, err = countPkgs()
	require.NoError(t, err)
	require.Zero(t, count)

	// Add a valid package followed by an unexpected leaf entry in the
	// channel's source bucket. A leaf must not be counted as a package,
	// including when its value is empty.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		pkg := chanstate.NewFwdPkg(shortChanID, 1, nil, nil)
		return packager.AddFwdPkg(tx, pkg)
	}, func() {})
	require.NoError(t, err)

	for _, value := range [][]byte{{1}, {}} {
		err = kvdb.Update(db, func(tx kvdb.RwTx) error {
			root := tx.ReadWriteBucket(
				chanstate.FwdPackagesBucketKey(),
			)
			var sourceKey [8]byte
			binary.BigEndian.PutUint64(
				sourceKey[:], shortChanID.ToUint64(),
			)
			source := root.NestedReadWriteBucket(sourceKey[:])

			var leafKey [8]byte
			binary.BigEndian.PutUint64(leafKey[:], 99)

			return source.Put(leafKey[:], value)
		}, func() {})
		require.NoError(t, err)

		count, err = countPkgs()
		require.ErrorIs(t, err, chanstate.ErrCorruptedFwdPkg)
		require.Zero(t, count)
	}
}

// TestPkgFilterBruteForce tests the behavior of a pkg filter up to size 1000,
// which is greater than the number of HTLCs we permit on a commitment txn.
// This should encapsulate every potential filter used in practice.
func TestPkgFilterBruteForce(t *testing.T) {
	t.Parallel()

	checkPkgFilterRange(t, 1000)
}

// checkPkgFilterRange verifies the behavior of a pkg filter when doing a linear
// insertion of `high` elements. This is primarily to test that IsFull functions
// properly for all relevant sizes of `high`.
func checkPkgFilterRange(t *testing.T, high int) {
	for i := uint16(0); i < uint16(high); i++ {
		f := chanstate.NewPkgFilter(i)

		if f.Count() != i {
			t.Fatalf("pkg filter count=%d is actually %d",
				i, f.Count())
		}
		checkPkgFilterEncodeDecode(t, i, f)

		for j := uint16(0); j < i; j++ {
			if f.Contains(j) {
				t.Fatalf("pkg filter count=%d contains %d "+
					"before being added", i, j)
			}

			f.Set(j)
			checkPkgFilterEncodeDecode(t, i, f)

			if !f.Contains(j) {
				t.Fatalf("pkg filter count=%d missing %d "+
					"after being added", i, j)
			}

			if j < i-1 && f.IsFull() {
				t.Fatalf("pkg filter count=%d already full", i)
			}
		}

		if !f.IsFull() {
			t.Fatalf("pkg filter count=%d not full", i)
		}
		checkPkgFilterEncodeDecode(t, i, f)
	}
}

// TestPkgFilterRand uses a random permutation to verify the proper behavior of
// the pkg filter if the entries are not inserted in-order.
func TestPkgFilterRand(t *testing.T) {
	t.Parallel()

	checkPkgFilterRand(t, 3, 17)
}

// checkPkgFilterRand checks the behavior of a pkg filter by randomly inserting
// indices and asserting the invariants. The order in which indices are inserted
// is parameterized by a base `b` coprime to `p`, and using modular
// exponentiation to generate all elements in [1,p).
func checkPkgFilterRand(t *testing.T, b, p uint16) {
	f := chanstate.NewPkgFilter(p)
	var j = b
	for i := uint16(1); i < p; i++ {
		if f.Contains(j) {
			t.Fatalf("pkg filter contains %d-%d "+
				"before being added", i, j)
		}

		f.Set(j)
		checkPkgFilterEncodeDecode(t, i, f)

		if !f.Contains(j) {
			t.Fatalf("pkg filter missing %d-%d "+
				"after being added", i, j)
		}

		if i < p-1 && f.IsFull() {
			t.Fatalf("pkg filter %d already full", i)
		}
		checkPkgFilterEncodeDecode(t, i, f)

		j = (b * j) % p
	}

	// Set 0 independently, since it will never be emitted by the generator.
	f.Set(0)
	checkPkgFilterEncodeDecode(t, p, f)

	if !f.IsFull() {
		t.Fatalf("pkg filter count=%d not full", p)
	}
	checkPkgFilterEncodeDecode(t, p, f)
}

// checkPkgFilterEncodeDecode tests the serialization of a pkg filter by:
//  1. writing it to a buffer
//  2. verifying the number of bytes written matches the filter's Size()
//  3. reconstructing the filter decoding the bytes
//  4. checking that the two filters are the same according to Equal
func checkPkgFilterEncodeDecode(t *testing.T, i uint16,
	f *chanstate.PkgFilter) {

	var b bytes.Buffer
	if err := f.Encode(&b); err != nil {
		t.Fatalf("unable to serialize pkg filter: %v", err)
	}

	// +2 for uint16 length
	size := uint16(len(b.Bytes()))
	if size != f.Size() {
		t.Fatalf("pkg filter count=%d serialized size differs, "+
			"Size(): %d, len(bytes): %v", i, f.Size(), size)
	}

	reader := bytes.NewReader(b.Bytes())

	f2 := &chanstate.PkgFilter{}
	if err := f2.Decode(reader); err != nil {
		t.Fatalf("unable to deserialize pkg filter: %v", err)
	}

	if !f.Equal(f2) {
		t.Fatalf("pkg filter count=%v does is not equal "+
			"after deserialization, want: %v, got %v",
			i, f, f2)
	}
}

var (
	chanID = lnwire.NewChanIDFromOutPoint(wire.OutPoint{})
)

func testSettleFails() []chanstate.LogUpdate {
	return []chanstate.LogUpdate{
		{
			LogIndex: 2,
			UpdateMsg: &lnwire.UpdateFulfillHTLC{
				ChanID:          chanID,
				ID:              0,
				PaymentPreimage: [32]byte{0},
			},
		},
		{
			LogIndex: 3,
			UpdateMsg: &lnwire.UpdateFailHTLC{
				ChanID: chanID,
				ID:     1,
				Reason: []byte{},
			},
		},
	}
}

func testAdds() []chanstate.LogUpdate {
	return []chanstate.LogUpdate{
		{
			LogIndex: 0,
			UpdateMsg: &lnwire.UpdateAddHTLC{
				ChanID:      chanID,
				ID:          1,
				Amount:      100,
				Expiry:      1000,
				PaymentHash: [32]byte{0},
			},
		},
		{
			LogIndex: 1,
			UpdateMsg: &lnwire.UpdateAddHTLC{
				ChanID:      chanID,
				ID:          1,
				Amount:      101,
				Expiry:      1001,
				PaymentHash: [32]byte{1},
			},
		},
	}
}

// TestPackagerEmptyFwdPkg checks that the state transitions exhibited by a
// forwarding package that contains no adds, fails or settles. We expect that
// the fwdpkg reaches FwdStateCompleted immediately after writing the forwarding
// decision via SetFwdFilter.
func TestPackagerEmptyFwdPkg(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")

	shortChanID := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(shortChanID)

	// To begin, there should be no forwarding packages on disk.
	fwdPkgs := loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}

	// Next, create and write a new forwarding package with no htlcs.
	fwdPkg := chanstate.NewFwdPkg(shortChanID, 0, nil, nil)

	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.AddFwdPkg(tx, fwdPkg)
	}, func() {}); err != nil {
		t.Fatalf("unable to add fwd pkg: %v", err)
	}

	// There should now be one fwdpkg on disk. Since no forwarding decision
	// has been written, we expect it to be FwdStateLockedIn. With no HTLCs,
	// the ack filter will have no elements, and should always return true.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateLockedIn)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], 0, 0)
	assertAckFilterIsFull(t, fwdPkgs[0], true)

	// Now, write the forwarding decision. In this case, its just an empty
	// fwd filter.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.SetFwdFilter(tx, fwdPkg.Height, fwdPkg.FwdFilter)
	}, func() {}); err != nil {
		t.Fatalf("unable to set fwdfiter: %v", err)
	}

	// We should still have one package on disk. Since the forwarding
	// decision has been written, it will minimally be in FwdStateProcessed.
	// However with no htlcs, it should leap frog to FwdStateCompleted.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateCompleted)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], 0, 0)
	assertAckFilterIsFull(t, fwdPkgs[0], true)

	// Lastly, remove the completed forwarding package from disk.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkg(tx, fwdPkg.Height)
	}, func() {}); err != nil {
		t.Fatalf("unable to remove fwdpkg: %v", err)
	}

	// Check that the fwd package was actually removed.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}
}

// TestPackagerOnlyAdds checks that the fwdpkg does not reach FwdStateCompleted
// as soon as all the adds in the package have been acked using AckAddHtlcs.
func TestPackagerOnlyAdds(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")

	shortChanID := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(shortChanID)

	// To begin, there should be no forwarding packages on disk.
	fwdPkgs := loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}

	adds := testAdds()

	// Next, create and write a new forwarding package that only has add
	// htlcs.
	fwdPkg := chanstate.NewFwdPkg(shortChanID, 0, adds, nil)

	nAdds := len(adds)

	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.AddFwdPkg(tx, fwdPkg)
	}, func() {}); err != nil {
		t.Fatalf("unable to add fwd pkg: %v", err)
	}

	// There should now be one fwdpkg on disk. Since no forwarding decision
	// has been written, we expect it to be FwdStateLockedIn. The package
	// has unacked add HTLCs, so the ack filter should not be full.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateLockedIn)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, 0)
	assertAckFilterIsFull(t, fwdPkgs[0], false)

	// Now, write the forwarding decision. Since we have not explicitly
	// added any adds to the fwdfilter, this would indicate that all of the
	// adds were 1) settled locally by this link (exit hop), or 2) the htlc
	// was failed locally.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.SetFwdFilter(tx, fwdPkg.Height, fwdPkg.FwdFilter)
	}, func() {}); err != nil {
		t.Fatalf("unable to set fwdfiter: %v", err)
	}

	for i := range adds {
		// We should still have one package on disk. Since the forwarding
		// decision has been written, it will minimally be in FwdStateProcessed.
		// However not allf of the HTLCs have been acked, so should not
		// have advanced further.
		fwdPkgs = loadFwdPkgs(t, db, packager)
		if len(fwdPkgs) != 1 {
			t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
		}
		assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateProcessed)
		assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, 0)
		assertAckFilterIsFull(t, fwdPkgs[0], false)

		addRef := chanstate.AddRef{
			Height: fwdPkg.Height,
			Index:  uint16(i),
		}

		if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
			return packager.AckAddHtlcs(tx, addRef)
		}, func() {}); err != nil {
			t.Fatalf("unable to ack add htlc: %v", err)
		}
	}

	// We should still have one package on disk. Now that all adds have been
	// acked, the ack filter should return true and the package should be
	// FwdStateCompleted since there are no other settle/fail packets.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateCompleted)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, 0)
	assertAckFilterIsFull(t, fwdPkgs[0], true)

	// Lastly, remove the completed forwarding package from disk.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkg(tx, fwdPkg.Height)
	}, func() {}); err != nil {
		t.Fatalf("unable to remove fwdpkg: %v", err)
	}

	// Check that the fwd package was actually removed.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}
}

// TestPackagerOnlySettleFails asserts that the fwdpkg remains in
// FwdStateProcessed after writing the forwarding decision when there are no
// adds in the fwdpkg. We expect this because an empty FwdFilter will always
// return true, but we are still waiting for the remaining fails and settles to
// be deleted.
func TestPackagerOnlySettleFails(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")

	shortChanID := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(shortChanID)

	// To begin, there should be no forwarding packages on disk.
	fwdPkgs := loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}

	// Next, create and write a new forwarding package that only has add
	// htlcs.
	settleFails := testSettleFails()
	fwdPkg := chanstate.NewFwdPkg(shortChanID, 0, nil, settleFails)

	nSettleFails := len(settleFails)

	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.AddFwdPkg(tx, fwdPkg)
	}, func() {}); err != nil {
		t.Fatalf("unable to add fwd pkg: %v", err)
	}

	// There should now be one fwdpkg on disk. Since no forwarding decision
	// has been written, we expect it to be FwdStateLockedIn. The package
	// has unacked add HTLCs, so the ack filter should not be full.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateLockedIn)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], 0, nSettleFails)
	assertAckFilterIsFull(t, fwdPkgs[0], true)

	// Now, write the forwarding decision. Since we have not explicitly
	// added any adds to the fwdfilter, this would indicate that all of the
	// adds were 1) settled locally by this link (exit hop), or 2) the htlc
	// was failed locally.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.SetFwdFilter(tx, fwdPkg.Height, fwdPkg.FwdFilter)
	}, func() {}); err != nil {
		t.Fatalf("unable to set fwdfiter: %v", err)
	}

	for i := range settleFails {
		// We should still have one package on disk. Since the
		// forwarding decision has been written, it will minimally be in
		// FwdStateProcessed. However, not all of the HTLCs have been
		// acked, so should not have advanced further.
		fwdPkgs = loadFwdPkgs(t, db, packager)
		if len(fwdPkgs) != 1 {
			t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
		}
		assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateProcessed)
		assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], 0, nSettleFails)
		assertSettleFailFilterIsFull(t, fwdPkgs[0], false)
		assertAckFilterIsFull(t, fwdPkgs[0], true)

		failSettleRef := chanstate.SettleFailRef{
			Source: shortChanID,
			Height: fwdPkg.Height,
			Index:  uint16(i),
		}

		if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
			return packager.AckSettleFails(tx, failSettleRef)
		}, func() {}); err != nil {
			t.Fatalf("unable to ack add htlc: %v", err)
		}
	}

	// We should still have one package on disk. Now that all settles and
	// fails have been removed, package should be FwdStateCompleted since
	// there are no other add packets.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateCompleted)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], 0, nSettleFails)
	assertSettleFailFilterIsFull(t, fwdPkgs[0], true)
	assertAckFilterIsFull(t, fwdPkgs[0], true)

	// Lastly, remove the completed forwarding package from disk.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkg(tx, fwdPkg.Height)
	}, func() {}); err != nil {
		t.Fatalf("unable to remove fwdpkg: %v", err)
	}

	// Check that the fwd package was actually removed.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}
}

// TestPackagerAddsThenSettleFails writes a fwdpkg containing both adds and
// settle/fails, then checks the behavior when the adds are acked before any of
// the settle fails. Here we expect pkg to remain in FwdStateProcessed while the
// remainder of the fail/settles are being deleted.
func TestPackagerAddsThenSettleFails(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")

	shortChanID := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(shortChanID)

	// To begin, there should be no forwarding packages on disk.
	fwdPkgs := loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}

	adds := testAdds()

	// Next, create and write a new forwarding package that only has add
	// htlcs.
	settleFails := testSettleFails()
	fwdPkg := chanstate.NewFwdPkg(shortChanID, 0, adds, settleFails)

	nAdds := len(adds)
	nSettleFails := len(settleFails)

	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.AddFwdPkg(tx, fwdPkg)
	}, func() {}); err != nil {
		t.Fatalf("unable to add fwd pkg: %v", err)
	}

	// There should now be one fwdpkg on disk. Since no forwarding decision
	// has been written, we expect it to be FwdStateLockedIn. The package
	// has unacked add HTLCs, so the ack filter should not be full.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateLockedIn)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
	assertAckFilterIsFull(t, fwdPkgs[0], false)

	// Now, write the forwarding decision. Since we have not explicitly
	// added any adds to the fwdfilter, this would indicate that all of the
	// adds were 1) settled locally by this link (exit hop), or 2) the htlc
	// was failed locally.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.SetFwdFilter(tx, fwdPkg.Height, fwdPkg.FwdFilter)
	}, func() {}); err != nil {
		t.Fatalf("unable to set fwdfiter: %v", err)
	}

	for i := range adds {
		// We should still have one package on disk. Since the forwarding
		// decision has been written, it will minimally be in FwdStateProcessed.
		// However not allf of the HTLCs have been acked, so should not
		// have advanced further.
		fwdPkgs = loadFwdPkgs(t, db, packager)
		if len(fwdPkgs) != 1 {
			t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
		}
		assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateProcessed)
		assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
		assertSettleFailFilterIsFull(t, fwdPkgs[0], false)
		assertAckFilterIsFull(t, fwdPkgs[0], false)

		addRef := chanstate.AddRef{
			Height: fwdPkg.Height,
			Index:  uint16(i),
		}

		if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
			return packager.AckAddHtlcs(tx, addRef)
		}, func() {}); err != nil {
			t.Fatalf("unable to ack add htlc: %v", err)
		}
	}

	for i := range settleFails {
		// We should still have one package on disk. Since the
		// forwarding decision has been written, it will minimally be in
		// FwdStateProcessed.  However not allf of the HTLCs have been
		// acked, so should not have advanced further.
		fwdPkgs = loadFwdPkgs(t, db, packager)
		if len(fwdPkgs) != 1 {
			t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
		}
		assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateProcessed)
		assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
		assertSettleFailFilterIsFull(t, fwdPkgs[0], false)
		assertAckFilterIsFull(t, fwdPkgs[0], true)

		failSettleRef := chanstate.SettleFailRef{
			Source: shortChanID,
			Height: fwdPkg.Height,
			Index:  uint16(i),
		}

		if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
			return packager.AckSettleFails(tx, failSettleRef)
		}, func() {}); err != nil {
			t.Fatalf("unable to remove settle/fail htlc: %v", err)
		}
	}

	// We should still have one package on disk. Now that all settles and
	// fails have been removed, package should be FwdStateCompleted since
	// there are no other add packets.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateCompleted)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
	assertSettleFailFilterIsFull(t, fwdPkgs[0], true)
	assertAckFilterIsFull(t, fwdPkgs[0], true)

	// Lastly, remove the completed forwarding package from disk.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkg(tx, fwdPkg.Height)
	}, func() {}); err != nil {
		t.Fatalf("unable to remove fwdpkg: %v", err)
	}

	// Check that the fwd package was actually removed.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}
}

// TestPackagerSettleFailsThenAdds writes a fwdpkg with both adds and
// settle/fails, then checks the behavior when the settle/fails are removed
// before any of the adds have been acked. This should cause the fwdpkg to
// remain in FwdStateProcessed until the final ack is recorded, at which point
// it should be promoted directly to FwdStateCompleted.since all adds have been
// removed.
func TestPackagerSettleFailsThenAdds(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")

	shortChanID := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(shortChanID)

	// To begin, there should be no forwarding packages on disk.
	fwdPkgs := loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}

	adds := testAdds()

	// Next, create and write a new forwarding package that has both add
	// and settle/fail htlcs.
	settleFails := testSettleFails()
	fwdPkg := chanstate.NewFwdPkg(shortChanID, 0, adds, settleFails)

	nAdds := len(adds)
	nSettleFails := len(settleFails)

	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.AddFwdPkg(tx, fwdPkg)
	}, func() {}); err != nil {
		t.Fatalf("unable to add fwd pkg: %v", err)
	}

	// There should now be one fwdpkg on disk. Since no forwarding decision
	// has been written, we expect it to be FwdStateLockedIn. The package
	// has unacked add HTLCs, so the ack filter should not be full.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateLockedIn)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
	assertAckFilterIsFull(t, fwdPkgs[0], false)

	// Now, write the forwarding decision. Since we have not explicitly
	// added any adds to the fwdfilter, this would indicate that all of the
	// adds were 1) settled locally by this link (exit hop), or 2) the htlc
	// was failed locally.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.SetFwdFilter(tx, fwdPkg.Height, fwdPkg.FwdFilter)
	}, func() {}); err != nil {
		t.Fatalf("unable to set fwdfiter: %v", err)
	}

	// Simulate another channel deleting the settle/fails it received from
	// the original fwd pkg.
	// TODO(conner): use different packager/s?
	for i := range settleFails {
		// We should still have one package on disk. Since the
		// forwarding decision has been written, it will minimally be in
		// FwdStateProcessed.  However none all of the add HTLCs have
		// been acked, so should not have advanced further.
		fwdPkgs = loadFwdPkgs(t, db, packager)
		if len(fwdPkgs) != 1 {
			t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
		}
		assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateProcessed)
		assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
		assertSettleFailFilterIsFull(t, fwdPkgs[0], false)
		assertAckFilterIsFull(t, fwdPkgs[0], false)

		failSettleRef := chanstate.SettleFailRef{
			Source: shortChanID,
			Height: fwdPkg.Height,
			Index:  uint16(i),
		}

		if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
			return packager.AckSettleFails(tx, failSettleRef)
		}, func() {}); err != nil {
			t.Fatalf("unable to remove settle/fail htlc: %v", err)
		}
	}

	// Now simulate this channel receiving a fail/settle for the adds in the
	// fwdpkg.
	for i := range adds {
		// Again, we should still have one package on disk and be in
		// FwdStateProcessed. This should not change until all of the
		// add htlcs have been acked.
		fwdPkgs = loadFwdPkgs(t, db, packager)
		if len(fwdPkgs) != 1 {
			t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
		}
		assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateProcessed)
		assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
		assertSettleFailFilterIsFull(t, fwdPkgs[0], true)
		assertAckFilterIsFull(t, fwdPkgs[0], false)

		addRef := chanstate.AddRef{
			Height: fwdPkg.Height,
			Index:  uint16(i),
		}

		if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
			return packager.AckAddHtlcs(tx, addRef)
		}, func() {}); err != nil {
			t.Fatalf("unable to ack add htlc: %v", err)
		}
	}

	// We should still have one package on disk. Now that all settles and
	// fails have been removed, package should be FwdStateCompleted since
	// there are no other add packets.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 1 {
		t.Fatalf("expected 1 fwdpkg, instead found %d", len(fwdPkgs))
	}
	assertFwdPkgState(t, fwdPkgs[0], chanstate.FwdStateCompleted)
	assertFwdPkgNumAddsSettleFails(t, fwdPkgs[0], nAdds, nSettleFails)
	assertSettleFailFilterIsFull(t, fwdPkgs[0], true)
	assertAckFilterIsFull(t, fwdPkgs[0], true)

	// Lastly, remove the completed forwarding package from disk.
	if err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkg(tx, fwdPkg.Height)
	}, func() {}); err != nil {
		t.Fatalf("unable to remove fwdpkg: %v", err)
	}

	// Check that the fwd package was actually removed.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	if len(fwdPkgs) != 0 {
		t.Fatalf("no forwarding packages should exist, found %d", len(fwdPkgs))
	}
}

// TestPackagerWipeAll checks that when the method is called, all the related
// forwarding packages will be removed.
func TestPackagerWipeAll(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")

	shortChanID := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(shortChanID)

	// To begin, there should be no forwarding packages on disk.
	fwdPkgs := loadFwdPkgs(t, db, packager)
	require.Empty(t, fwdPkgs, "no forwarding packages should exist")

	// Now, check we can wipe without error since it's a noop.
	err := kvdb.Update(db, packager.Wipe, func() {})
	require.NoError(t, err, "unable to wipe fwdpkg")

	// Next, create and write two forwarding packages with no htlcs.
	fwdPkg1 := chanstate.NewFwdPkg(shortChanID, 0, nil, nil)
	fwdPkg2 := chanstate.NewFwdPkg(shortChanID, 1, nil, nil)

	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		if err := packager.AddFwdPkg(tx, fwdPkg2); err != nil {
			return err
		}
		return packager.AddFwdPkg(tx, fwdPkg1)
	}, func() {})
	require.NoError(t, err, "unable to add fwd pkg")

	// There should now be two fwdpkgs on disk.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	require.Equal(t, 2, len(fwdPkgs), "expected 2 fwdpkg")

	// Now, wipe all forwarding packages from disk.
	err = kvdb.Update(db, packager.Wipe, func() {})
	require.NoError(t, err, "unable to wipe fwdpkg")

	// Check that the packages were actually removed.
	fwdPkgs = loadFwdPkgs(t, db, packager)
	require.Empty(t, fwdPkgs, "no forwarding packages should exist")
}

// assertFwdPkgState checks the current state of a fwdpkg meets our
// expectations.
func assertFwdPkgState(t *testing.T, fwdPkg *chanstate.FwdPkg,
	state chanstate.FwdState) {

	_, _, line, _ := runtime.Caller(1)
	if fwdPkg.State != state {
		t.Fatalf("line %d: expected fwdpkg in state %v, found %v",
			line, state, fwdPkg.State)
	}
}

// assertFwdPkgNumAddsSettleFails checks that the number of adds and
// settle/fail log updates are correct.
func assertFwdPkgNumAddsSettleFails(t *testing.T, fwdPkg *chanstate.FwdPkg,
	expectedNumAdds, expectedNumSettleFails int) {
	_, _, line, _ := runtime.Caller(1)
	if len(fwdPkg.Adds) != expectedNumAdds {
		t.Fatalf("line %d: expected fwdpkg to have %d adds, found %d",
			line, expectedNumAdds, len(fwdPkg.Adds))
	}

	if len(fwdPkg.SettleFails) != expectedNumSettleFails {
		t.Fatalf("line %d: expected fwdpkg to have %d settle/fails, found %d",
			line, expectedNumSettleFails, len(fwdPkg.SettleFails))
	}
}

// assertAckFilterIsFull checks whether or not a fwdpkg's ack filter matches our
// expected full-ness.
func assertAckFilterIsFull(t *testing.T, fwdPkg *chanstate.FwdPkg,
	expected bool) {

	_, _, line, _ := runtime.Caller(1)
	if fwdPkg.AckFilter.IsFull() != expected {
		t.Fatalf("line %d: expected fwdpkg ack filter IsFull to be %v, "+
			"found %v", line, expected, fwdPkg.AckFilter.IsFull())
	}
}

// assertSettleFailFilterIsFull checks whether or not a fwdpkg's settle fail
// filter matches our expected full-ness.
func assertSettleFailFilterIsFull(t *testing.T, fwdPkg *chanstate.FwdPkg,
	expected bool) {

	_, _, line, _ := runtime.Caller(1)
	if fwdPkg.SettleFailFilter.IsFull() != expected {
		t.Fatalf("line %d: expected fwdpkg settle/fail filter IsFull to be %v, "+
			"found %v", line, expected, fwdPkg.SettleFailFilter.IsFull())
	}
}

// loadFwdPkgs is a helper method that reads all forwarding packages for a
// particular packager.
func loadFwdPkgs(t *testing.T, db kvdb.Backend,
	packager chanstate.FwdPackager) []*chanstate.FwdPkg {

	var fwdPkgs []*chanstate.FwdPkg
	if err := kvdb.View(db, func(tx kvdb.RTx) error {
		var err error
		fwdPkgs, err = packager.LoadFwdPkgs(tx)
		return err
	}, func() {
		fwdPkgs = nil
	}); err != nil {
		t.Fatalf("unable to load fwd pkgs: %v", err)
	}

	return fwdPkgs
}

// TestSwitchPackagerLoadChannelFwdPkgsSet verifies that the batched fwd pkg
// load returns the same fwd pkgs as the per-channel call, that channels with
// no fwd pkgs are silently skipped, and that pkgs from distinct channels are
// not mixed up.
func TestSwitchPackagerLoadChannelFwdPkgsSet(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")

	// Channel 1: two pkgs (heights 0 and 1).
	ch1 := lnwire.NewShortChanIDFromInt(1)
	ch1Packager := chanstate.NewChannelPackager(ch1)

	// Channel 2: one pkg (height 7), distinct height to test multi-height
	// ordering.
	ch2 := lnwire.NewShortChanIDFromInt(2)
	ch2Packager := chanstate.NewChannelPackager(ch2)

	// Channel 3: deliberately has no fwd pkgs on disk. It must be silently
	// dropped from the result, not surface as an error.
	ch3 := lnwire.NewShortChanIDFromInt(3)

	err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		ch1Pkg0 := chanstate.NewFwdPkg(
			ch1, 0, testAdds(), testSettleFails(),
		)
		if err := ch1Packager.AddFwdPkg(tx, ch1Pkg0); err != nil {
			return err
		}

		ch1Pkg1 := chanstate.NewFwdPkg(
			ch1, 1, testAdds(), testSettleFails(),
		)
		if err := ch1Packager.AddFwdPkg(tx, ch1Pkg1); err != nil {
			return err
		}

		ch2Pkg := chanstate.NewFwdPkg(
			ch2, 7, testAdds(), testSettleFails(),
		)

		return ch2Packager.AddFwdPkg(tx, ch2Pkg)
	}, func() {})
	require.NoError(t, err)

	// Validate against the per-channel call. Construct the expected
	// concatenation in the same order LoadChannelFwdPkgsSet processes its
	// inputs.
	switchPkgr := chanstate.NewSwitchPackager()
	var perChannel []*chanstate.FwdPkg
	err = kvdb.View(db, func(tx kvdb.RTx) error {
		for _, source := range []lnwire.ShortChannelID{ch1, ch3, ch2} {
			pkgs, err := switchPkgr.LoadChannelFwdPkgs(tx, source)
			if err != nil {
				return err
			}
			perChannel = append(perChannel, pkgs...)
		}

		return nil
	}, func() { perChannel = nil })
	require.NoError(t, err)

	var batched []*chanstate.FwdPkg
	err = kvdb.View(db, func(tx kvdb.RTx) error {
		var err error
		batched, err = switchPkgr.LoadChannelFwdPkgsSet(
			tx, []lnwire.ShortChannelID{ch1, ch3, ch2},
		)

		return err
	}, func() { batched = nil })
	require.NoError(t, err)

	require.Len(t, batched, 3, "expected 3 fwd pkgs across the channel set")
	require.Equal(t, perChannel, batched,
		"batched load must match per-channel concatenation")

	// Sources should track which channel each pkg belongs to.
	require.Equal(t, ch1, batched[0].Source)
	require.Equal(t, ch1, batched[1].Source)
	require.Equal(t, ch2, batched[2].Source)

	// Empty input should yield no work and no error.
	var empty []*chanstate.FwdPkg
	err = kvdb.View(db, func(tx kvdb.RTx) error {
		var err error
		empty, err = switchPkgr.LoadChannelFwdPkgsSet(tx, nil)

		return err
	}, func() { empty = nil })
	require.NoError(t, err)
	require.Empty(t, empty)
}

// TestSwitchPackagerLoadChannelFwdPkgsSetErrors verifies that
// LoadChannelFwdPkgsSet handles an absent root bucket gracefully and surfaces
// ErrCorruptedFwdPkg with channel context when on-disk data is malformed.
func TestSwitchPackagerLoadChannelFwdPkgsSetErrors(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")
	switchPkgr := chanstate.NewSwitchPackager()
	ch1 := lnwire.NewShortChanIDFromInt(1)
	ch2 := lnwire.NewShortChanIDFromInt(2)

	// Querying non-empty sources before the root fwd-packages bucket exists
	// should return an empty slice and no error.
	var pkgs []*chanstate.FwdPkg
	err := kvdb.View(db, func(tx kvdb.RTx) error {
		var err error
		pkgs, err = switchPkgr.LoadChannelFwdPkgsSet(
			tx, []lnwire.ShortChannelID{ch1, ch2},
		)

		return err
	}, func() { pkgs = nil })
	require.NoError(t, err)
	require.Empty(t, pkgs)

	// Populate ch1 cleanly, then corrupt ch2's source bucket with a
	// non-8-byte key so ForEach returns ErrCorruptedFwdPkg wrapped with
	// ch2's SCID.
	ch1Packager := chanstate.NewChannelPackager(ch1)
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		pkg := chanstate.NewFwdPkg(
			ch1, 1, testAdds(), testSettleFails(),
		)
		if err := ch1Packager.AddFwdPkg(tx, pkg); err != nil {
			return err
		}

		root := tx.ReadWriteBucket(chanstate.FwdPackagesBucketKey())
		var sourceKey [8]byte
		binary.BigEndian.PutUint64(sourceKey[:], ch2.ToUint64())
		sourceBkt, err := root.CreateBucketIfNotExists(sourceKey[:])
		if err != nil {
			return err
		}

		return sourceBkt.Put([]byte("bad"), []byte{1})
	}, func() {})
	require.NoError(t, err)

	err = kvdb.View(db, func(tx kvdb.RTx) error {
		_, err := switchPkgr.LoadChannelFwdPkgsSet(
			tx, []lnwire.ShortChannelID{ch1, ch2},
		)

		return err
	}, func() {})
	require.ErrorIs(t, err, chanstate.ErrCorruptedFwdPkg)
	require.ErrorContains(t, err, ch2.String())

	// Replace ch2's bad key with an 8-byte leaf key instead of a height
	// bucket so loadFwdPkg returns ErrCorruptedFwdPkg wrapped with ch2's
	// SCID.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		root := tx.ReadWriteBucket(chanstate.FwdPackagesBucketKey())
		var sourceKey [8]byte
		binary.BigEndian.PutUint64(sourceKey[:], ch2.ToUint64())
		sourceBkt := root.NestedReadWriteBucket(sourceKey[:])
		if err := sourceBkt.Delete([]byte("bad")); err != nil {
			return err
		}

		var heightKey [8]byte
		binary.BigEndian.PutUint64(heightKey[:], 5)

		return sourceBkt.Put(heightKey[:], []byte{1})
	}, func() {})
	require.NoError(t, err)

	err = kvdb.View(db, func(tx kvdb.RTx) error {
		_, err := switchPkgr.LoadChannelFwdPkgsSet(
			tx, []lnwire.ShortChannelID{ch1, ch2},
		)

		return err
	}, func() {})
	require.ErrorIs(t, err, chanstate.ErrCorruptedFwdPkg)
	require.ErrorContains(t, err, ch2.String())
}

// TestLoadCompletedFwdPkgHeights verifies that LoadCompletedFwdPkgHeights
// identifies only FwdStateCompleted packages by inspecting filter metadata
// without reading HTLC payload buckets, and properly reports corruption.
func TestLoadCompletedFwdPkgHeights(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")
	ch1 := lnwire.NewShortChanIDFromInt(1)
	ch2 := lnwire.NewShortChanIDFromInt(2)
	packager := chanstate.NewChannelPackager(ch1)
	otherPackager := chanstate.NewChannelPackager(ch2)

	loadCompleted := func(p *chanstate.ChannelPackager) ([]uint64, error) {
		var heights []uint64
		err := kvdb.View(db, func(tx kvdb.RTx) error {
			var err error
			heights, err = p.LoadCompletedFwdPkgHeights(tx)

			return err
		}, func() {
			heights = nil
		})

		return heights, err
	}

	// Before the root bucket exists, querying should succeed with no
	// completed heights.
	heights, err := loadCompleted(packager)
	require.NoError(t, err)
	require.Empty(t, heights)

	adds := testAdds()
	settleFails := testSettleFails()

	// Populate ch1 with packages in every lifecycle state:
	// - height 1: FwdStateLockedIn (no fwd filter)
	// - height 2: FwdStateProcessed with unacked adds
	// - height 3: FwdStateProcessed with unacked settle/fails
	// - height 4: empty package, fwd filter set -> FwdStateCompleted
	// - height 5: adds + settle/fails, fwd filter set and all acked
	//             -> FwdStateCompleted
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		pkg1 := chanstate.NewFwdPkg(ch1, 1, adds, settleFails)
		if err := packager.AddFwdPkg(tx, pkg1); err != nil {
			return err
		}

		pkg2 := chanstate.NewFwdPkg(ch1, 2, adds, nil)
		if err := packager.AddFwdPkg(tx, pkg2); err != nil {
			return err
		}
		err := packager.SetFwdFilter(tx, 2, pkg2.FwdFilter)
		if err != nil {
			return err
		}

		pkg3 := chanstate.NewFwdPkg(ch1, 3, nil, settleFails)
		if err := packager.AddFwdPkg(tx, pkg3); err != nil {
			return err
		}
		err = packager.SetFwdFilter(tx, 3, pkg3.FwdFilter)
		if err != nil {
			return err
		}

		pkg4 := chanstate.NewFwdPkg(ch1, 4, nil, nil)
		if err := packager.AddFwdPkg(tx, pkg4); err != nil {
			return err
		}
		err = packager.SetFwdFilter(tx, 4, pkg4.FwdFilter)
		if err != nil {
			return err
		}

		pkg5 := chanstate.NewFwdPkg(ch1, 5, adds, settleFails)
		if err := packager.AddFwdPkg(tx, pkg5); err != nil {
			return err
		}
		err = packager.SetFwdFilter(tx, 5, pkg5.FwdFilter)
		if err != nil {
			return err
		}

		for i := range adds {
			err := packager.AckAddHtlcs(tx, chanstate.AddRef{
				Height: 5,
				Index:  uint16(i),
			})
			if err != nil {
				return err
			}
		}

		for i := range settleFails {
			err := packager.AckSettleFails(
				tx, chanstate.SettleFailRef{
					Source: ch1,
					Height: 5,
					Index:  uint16(i),
				},
			)
			if err != nil {
				return err
			}
		}

		return nil
	}, func() {})
	require.NoError(t, err)

	// Querying a channel with no bucket should return empty.
	heights, err = loadCompleted(otherPackager)
	require.NoError(t, err)
	require.Empty(t, heights)

	// Only heights 4 and 5 should be returned as completed.
	heights, err = loadCompleted(packager)
	require.NoError(t, err)
	require.Equal(t, []uint64{4, 5}, heights)

	// Corrupt an HTLC payload inside height 5's add-updates bucket to
	// confirm LoadCompletedFwdPkgHeights never touches HTLC payload
	// buckets.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		root := tx.ReadWriteBucket(chanstate.FwdPackagesBucketKey())
		var sourceKey, heightKey [8]byte
		binary.BigEndian.PutUint64(sourceKey[:], ch1.ToUint64())
		binary.BigEndian.PutUint64(heightKey[:], 5)

		heightBkt := root.NestedReadWriteBucket(sourceKey[:]).
			NestedReadWriteBucket(heightKey[:])
		addBkt := heightBkt.NestedReadWriteBucket([]byte("add-updates"))

		return addBkt.Put([]byte{0, 0}, []byte("not-a-valid-htlc"))
	}, func() {})
	require.NoError(t, err)

	heights, err = loadCompleted(packager)
	require.NoError(t, err)
	require.Equal(t, []uint64{4, 5}, heights)

	// Missing ackFilterKey on a height bucket should return
	// ErrCorruptedFwdPkg.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		root := tx.ReadWriteBucket(chanstate.FwdPackagesBucketKey())
		var sourceKey, heightKey [8]byte
		binary.BigEndian.PutUint64(sourceKey[:], ch1.ToUint64())
		binary.BigEndian.PutUint64(heightKey[:], 4)

		heightBkt := root.NestedReadWriteBucket(sourceKey[:]).
			NestedReadWriteBucket(heightKey[:])

		return heightBkt.Delete([]byte("ack-filter-key"))
	}, func() {})
	require.NoError(t, err)

	_, err = loadCompleted(packager)
	require.ErrorIs(t, err, chanstate.ErrCorruptedFwdPkg)

	// A non-8-byte key in a source bucket should return ErrCorruptedFwdPkg.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		root := tx.ReadWriteBucket(chanstate.FwdPackagesBucketKey())
		var sourceKey [8]byte
		binary.BigEndian.PutUint64(sourceKey[:], ch2.ToUint64())
		sourceBkt, err := root.CreateBucketIfNotExists(sourceKey[:])
		if err != nil {
			return err
		}

		return sourceBkt.Put([]byte("bad"), []byte{1})
	}, func() {})
	require.NoError(t, err)

	_, err = loadCompleted(otherPackager)
	require.ErrorIs(t, err, chanstate.ErrCorruptedFwdPkg)
}

// TestLoadCompletedFwdPkgHeightsCorrupted verifies that a completed package
// which LoadFwdPkgs refuses to load for a missing bucket or an invalid filter
// isn't reported as completed, and thereby as removable, by
// LoadCompletedFwdPkgHeights either.
func TestLoadCompletedFwdPkgHeightsCorrupted(t *testing.T) {
	t.Parallel()

	const height = 1

	tests := []struct {
		name string

		// corrupt damages the bucket of the package.
		corrupt func(heightBkt kvdb.RwBucket) error

		// errIs is the error both loaders are expected to return. If
		// nil, any error is accepted.
		errIs error
	}{
		{
			name: "missing add bucket",
			corrupt: func(heightBkt kvdb.RwBucket) error {
				return heightBkt.DeleteNestedBucket(
					[]byte("add-updates"),
				)
			},
			errIs: chanstate.ErrCorruptedFwdPkg,
		},
		{
			name: "missing settle fail bucket",
			corrupt: func(heightBkt kvdb.RwBucket) error {
				return heightBkt.DeleteNestedBucket(
					[]byte("fail-settle-updates"),
				)
			},
			errIs: chanstate.ErrCorruptedFwdPkg,
		},
		{
			name: "missing settle fail filter",
			corrupt: func(heightBkt kvdb.RwBucket) error {
				return heightBkt.Delete(
					[]byte("settle-fail-filter-key"),
				)
			},
			errIs: chanstate.ErrCorruptedFwdPkg,
		},
		{
			name: "invalid fwd filter",
			corrupt: func(heightBkt kvdb.RwBucket) error {
				return heightBkt.Put(
					[]byte("fwd-filter-key"), []byte{0},
				)
			},
		},
		{
			name: "invalid ack filter",
			corrupt: func(heightBkt kvdb.RwBucket) error {
				return heightBkt.Put(
					[]byte("ack-filter-key"), []byte{0},
				)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			db := makeFwdPkgDB(t, "")
			source := lnwire.NewShortChanIDFromInt(1)
			packager := chanstate.NewChannelPackager(source)

			// Write an empty package and mark it as processed,
			// which completes it.
			err := kvdb.Update(db, func(tx kvdb.RwTx) error {
				pkg := chanstate.NewFwdPkg(
					source, height, nil, nil,
				)
				err := packager.AddFwdPkg(tx, pkg)
				if err != nil {
					return err
				}

				return packager.SetFwdFilter(
					tx, height, pkg.FwdFilter,
				)
			}, func() {})
			require.NoError(t, err)

			loadCompleted := func() ([]uint64, error) {
				var heights []uint64
				err := kvdb.View(db, func(tx kvdb.RTx) error {
					var err error
					heights, err = packager.
						LoadCompletedFwdPkgHeights(tx)

					return err
				}, func() {
					heights = nil
				})

				return heights, err
			}

			loadAll := func() error {
				return kvdb.View(db, func(tx kvdb.RTx) error {
					_, err := packager.LoadFwdPkgs(tx)

					return err
				}, func() {})
			}

			// The intact package loads and is completed.
			require.NoError(t, loadAll())
			heights, err := loadCompleted()
			require.NoError(t, err)
			require.Equal(t, []uint64{height}, heights)

			err = kvdb.Update(db, func(tx kvdb.RwTx) error {
				root := tx.ReadWriteBucket(
					chanstate.FwdPackagesBucketKey(),
				)

				var sourceKey, heightKey [8]byte
				binary.BigEndian.PutUint64(
					sourceKey[:], source.ToUint64(),
				)
				binary.BigEndian.PutUint64(heightKey[:], height)

				heightBkt := root.
					NestedReadWriteBucket(sourceKey[:]).
					NestedReadWriteBucket(heightKey[:])

				return test.corrupt(heightBkt)
			}, func() {})
			require.NoError(t, err)

			// Both loaders now reject the package.
			loadErr := loadAll()
			_, completedErr := loadCompleted()
			require.Error(t, loadErr)
			require.Error(t, completedErr)

			if test.errIs != nil {
				require.ErrorIs(t, loadErr, test.errIs)
				require.ErrorIs(t, completedErr, test.errIs)
			}
		})
	}
}

// TestRemovePkgs verifies batched forwarding package deletion semantics,
// including empty input, partial subset deletion, and error cases.
func TestRemovePkgs(t *testing.T) {
	t.Parallel()

	db := makeFwdPkgDB(t, "")
	ch1 := lnwire.NewShortChanIDFromInt(1)
	ch2 := lnwire.NewShortChanIDFromInt(2)
	packager := chanstate.NewChannelPackager(ch1)
	missingPackager := chanstate.NewChannelPackager(ch2)

	// Empty height list is a no-op even before the root bucket exists.
	err := kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkgs(tx)
	}, func() {})
	require.NoError(t, err)

	// Add 5 packages at heights 1..5.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		for h := uint64(1); h <= 5; h++ {
			pkg := chanstate.NewFwdPkg(ch1, h, nil, nil)
			if err := packager.AddFwdPkg(tx, pkg); err != nil {
				return err
			}
		}

		return nil
	}, func() {})
	require.NoError(t, err)

	// Remove heights 1, 3, and 5 in one call; heights 2 and 4 must remain.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkgs(tx, 1, 3, 5)
	}, func() {})
	require.NoError(t, err)

	remaining := loadFwdPkgs(t, db, packager)
	require.Len(t, remaining, 2)
	require.Equal(t, uint64(2), remaining[0].Height)
	require.Equal(t, uint64(4), remaining[1].Height)

	// Attempting to remove a non-existent height returns ErrBucketNotFound.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		return packager.RemovePkgs(tx, 2, 999)
	}, func() {})
	require.ErrorIs(t, err, kvdb.ErrBucketNotFound)

	// Because the transaction aborted, height 2 must still be present.
	remaining = loadFwdPkgs(t, db, packager)
	require.Len(t, remaining, 2)

	// Attempting to remove from a missing source bucket returns
	// ErrCorruptedFwdPkg.
	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		return missingPackager.RemovePkgs(tx, 1)
	}, func() {})
	require.ErrorIs(t, err, chanstate.ErrCorruptedFwdPkg)
}

// BenchmarkLoadCompletedFwdPkgHeights compares full deserialization via
// LoadFwdPkgs against the metadata-only LoadCompletedFwdPkgHeights scan across
// a channel with 500 completed forwarding packages containing HTLC payloads.
func BenchmarkLoadCompletedFwdPkgHeights(b *testing.B) {
	const numPkgs = 500

	db, cleanup, err := kvdb.GetTestBackend(b.TempDir(), "fwdpkg")
	require.NoError(b, err)
	b.Cleanup(cleanup)

	scid := lnwire.NewShortChanIDFromInt(1)
	packager := chanstate.NewChannelPackager(scid)
	adds := testAdds()
	settleFails := testSettleFails()

	err = kvdb.Update(db, func(tx kvdb.RwTx) error {
		for h := uint64(1); h <= numPkgs; h++ {
			pkg := chanstate.NewFwdPkg(scid, h, adds, settleFails)
			if err := packager.AddFwdPkg(tx, pkg); err != nil {
				return err
			}
			err := packager.SetFwdFilter(tx, h, pkg.FwdFilter)
			if err != nil {
				return err
			}

			for i := range adds {
				err := packager.AckAddHtlcs(
					tx, chanstate.AddRef{
						Height: h,
						Index:  uint16(i),
					},
				)
				if err != nil {
					return err
				}
			}

			for i := range settleFails {
				err := packager.AckSettleFails(
					tx, chanstate.SettleFailRef{
						Source: scid,
						Height: h,
						Index:  uint16(i),
					},
				)
				if err != nil {
					return err
				}
			}
		}

		return nil
	}, func() {})
	require.NoError(b, err)

	b.Run("LoadFwdPkgs", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var completed int
			err := kvdb.View(db, func(tx kvdb.RTx) error {
				pkgs, err := packager.LoadFwdPkgs(tx)
				if err != nil {
					return err
				}
				for _, pkg := range pkgs {
					if pkg.State ==
						chanstate.FwdStateCompleted {

						completed++
					}
				}

				return nil
			}, func() {
				completed = 0
			})
			require.NoError(b, err)
			require.Equal(b, numPkgs, completed)
		}
	})

	b.Run("LoadCompletedFwdPkgHeights", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var heights []uint64
			err := kvdb.View(db, func(tx kvdb.RTx) error {
				var err error
				heights, err = packager.
					LoadCompletedFwdPkgHeights(tx)

				return err
			}, func() {
				heights = nil
			})
			require.NoError(b, err)
			require.Len(b, heights, numPkgs)
		}
	})
}

// makeFwdPkgDB initializes a test database for forwarding packages. If the
// provided path is an empty, it will create a temp dir/file to use.
func makeFwdPkgDB(t testing.TB, path string) kvdb.Backend { //nolint:unparam
	if path == "" {
		path = filepath.Join(t.TempDir(), "fwdpkg.db")
	}

	bdb, err := kvdb.Create(
		kvdb.BoltBackendName, path, true, kvdb.DefaultDBTimeout, false,
	)
	require.NoError(t, err, "unable to open boltdb")

	return bdb
}
