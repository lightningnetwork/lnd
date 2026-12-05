package lnrpc_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/gorilla/websocket"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnrpc/wtclientrpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// mockWalletKitClient is a testify mock for the WalletKitClient RPCs exercised
// by the generated grpc-gateway WebSocket regression tests.
type mockWalletKitClient struct {
	mock.Mock
	walletrpc.WalletKitClient
}

// ListLeases forwards the call to the embedded testify mock.
func (m *mockWalletKitClient) ListLeases(ctx context.Context,
	in *walletrpc.ListLeasesRequest,
	_ ...grpc.CallOption) (*walletrpc.ListLeasesResponse, error) {

	args := m.Called(ctx, in)
	resp, _ := args.Get(0).(*walletrpc.ListLeasesResponse)

	return resp, args.Error(1)
}

// ReleaseOutput forwards the call to the embedded testify mock.
func (m *mockWalletKitClient) ReleaseOutput(ctx context.Context,
	in *walletrpc.ReleaseOutputRequest,
	_ ...grpc.CallOption) (*walletrpc.ReleaseOutputResponse, error) {

	args := m.Called(ctx, in)
	resp, _ := args.Get(0).(*walletrpc.ReleaseOutputResponse)

	return resp, args.Error(1)
}

// mockWatchtowerClient is a testify mock for the WatchtowerClientClient RPC
// exercised by the generated grpc-gateway WebSocket regression tests.
type mockWatchtowerClient struct {
	mock.Mock
	wtclientrpc.WatchtowerClientClient
}

// DeactivateTower forwards the call to the embedded testify mock.
func (m *mockWatchtowerClient) DeactivateTower(ctx context.Context,
	in *wtclientrpc.DeactivateTowerRequest,
	_ ...grpc.CallOption) (*wtclientrpc.DeactivateTowerResponse, error) {

	args := m.Called(ctx, in)
	resp, _ := args.Get(0).(*wtclientrpc.DeactivateTowerResponse)

	return resp, args.Error(1)
}

// newGatewayTestServer wraps mux in NewWebSocketProxy and exposes it over an
// httptest server, asserting mock expectations after the server closes.
func newGatewayTestServer(t *testing.T, mux *runtime.ServeMux,
	m *mock.Mock) string {

	t.Helper()

	proxy := lnrpc.NewWebSocketProxy(
		mux, btclog.Disabled, 0, 0, lnrpc.LndClientStreamingURIs,
	)
	server := httptest.NewServer(proxy)
	t.Cleanup(func() {
		server.Close()
		m.AssertExpectations(t)
	})

	return "ws" + strings.TrimPrefix(server.URL, "http")
}

// dialAndReadBodylessWS dials wsURL without sending any client frame and reads
// a single WebSocket response frame within a bounded deadline.
func dialAndReadBodylessWS(t *testing.T, wsURL string) (int, []byte) {
	t.Helper()

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	defer func() {
		_ = conn.Close()
	}()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	msgType, payload, err := conn.ReadMessage()
	require.NoError(t, err)

	return msgType, payload
}

// TestWebSocketProxyListLeasesBodylessPostSuccess verifies that the generated
// grpc-gateway v2.29.0 WalletKit ListLeases bodyless POST route replies over
// WebSocket without requiring a client frame.
func TestWebSocketProxyListLeasesBodylessPostSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Register the generated WalletKit client handler backed by a
	// one-shot mock expecting ListLeases.
	walletMock := &mockWalletKitClient{}
	matchReq := mock.MatchedBy(func(req *walletrpc.ListLeasesRequest) bool {
		return req != nil
	})
	walletMock.On("ListLeases", mock.Anything, matchReq).
		Return(&walletrpc.ListLeasesResponse{}, nil).Once()

	mux := runtime.NewServeMux()
	err := walletrpc.RegisterWalletKitHandlerClient(
		t.Context(), mux, walletMock,
	)
	require.NoError(t, err)
	wsURL := newGatewayTestServer(t, mux, &walletMock.Mock)

	// Act: Dial ListLeases with POST override without sending a frame.
	msgType, payload := dialAndReadBodylessWS(
		t, wsURL+"/v2/wallet/utxos/leases?method=POST",
	)

	// Assert: Verify the empty lease list JSON response arrived promptly.
	require.Equal(t, websocket.TextMessage, msgType)
	require.JSONEq(t, `{"lockedUtxos":[]}`, string(payload))
}

// TestWebSocketProxyDeactivateTowerBodylessPostSuccess verifies that the
// generated grpc-gateway v2.29.0 WatchtowerClient DeactivateTower bodyless POST
// route replies over WebSocket without requiring a client frame.
func TestWebSocketProxyDeactivateTowerBodylessPostSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Generate a valid compressed tower public key and register
	// the generated WatchtowerClient handler with a one-shot mock.
	towerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	towerPubkey := towerKey.PubKey().SerializeCompressed()
	encodedPubkey := base64.URLEncoding.EncodeToString(towerPubkey)
	status := fmt.Sprintf(
		"Successful deactivation of tower: %x", towerPubkey,
	)

	wtMock := &mockWatchtowerClient{}
	matchReq := mock.MatchedBy(func(
		req *wtclientrpc.DeactivateTowerRequest) bool {

		return req != nil && bytes.Equal(req.Pubkey, towerPubkey)
	})
	resp := &wtclientrpc.DeactivateTowerResponse{Status: status}
	wtMock.On("DeactivateTower", mock.Anything, matchReq).
		Return(resp, nil).Once()

	mux := runtime.NewServeMux()
	err = wtclientrpc.RegisterWatchtowerClientHandlerClient(
		t.Context(), mux, wtMock,
	)
	require.NoError(t, err)
	wsURL := newGatewayTestServer(t, mux, &wtMock.Mock)

	// Act: Dial DeactivateTower with POST override without sending a frame.
	path := "/v2/watchtower/client/tower/deactivate/" +
		encodedPubkey + "?method=POST"
	msgType, payload := dialAndReadBodylessWS(t, wsURL+path)

	// Assert: Verify the deactivation status JSON response arrived.
	require.Equal(t, websocket.TextMessage, msgType)
	require.JSONEq(t, fmt.Sprintf(`{"status":%q}`, status), string(payload))
}

// TestWebSocketProxyReleaseOutputBodyBearingPostSuccess verifies that a real
// generated grpc-gateway v2.29.0 body-bearing POST route still decodes the
// WebSocket request body before its post-decode discard drain and returns the
// expected JSON response.
func TestWebSocketProxyReleaseOutputBodyBearingPostSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Prepare a valid 32-byte lease ID and outpoint payload for
	// ReleaseOutput and register only the WalletKit client handler with a
	// one-shot mock asserting the decoded request fields.
	leaseID := bytes.Repeat([]byte{0x11}, 32)
	txidBytes := bytes.Repeat([]byte{0x22}, 32)
	const outputIndex = uint32(1)
	releaseStatus := fmt.Sprintf(
		"output %s:%d released",
		hex.EncodeToString(txidBytes), outputIndex,
	)

	walletMock := &mockWalletKitClient{}
	matchReq := mock.MatchedBy(func(
		req *walletrpc.ReleaseOutputRequest) bool {

		if req == nil || req.Outpoint == nil {
			return false
		}

		return bytes.Equal(req.Id, leaseID) &&
			bytes.Equal(req.Outpoint.TxidBytes, txidBytes) &&
			req.Outpoint.OutputIndex == outputIndex
	})
	releaseResp := &walletrpc.ReleaseOutputResponse{Status: releaseStatus}
	walletMock.On("ReleaseOutput", mock.Anything, matchReq).
		Return(releaseResp, nil).Once()

	mux := runtime.NewServeMux()
	err := walletrpc.RegisterWalletKitHandlerClient(
		t.Context(), mux, walletMock,
	)
	require.NoError(t, err)
	wsURL := newGatewayTestServer(t, mux, &walletMock.Mock)

	encodedTxid := base64.StdEncoding.EncodeToString(txidBytes)
	reqBody, err := json.Marshal(map[string]any{
		"id": base64.StdEncoding.EncodeToString(leaseID),
		"outpoint": map[string]any{
			"txid_bytes":   encodedTxid,
			"output_index": outputIndex,
		},
	})
	require.NoError(t, err)

	// Act: Dial the body-bearing POST route, send the JSON request frame,
	// and read the JSON response frame.
	conn, resp, err := websocket.DefaultDialer.Dial(
		wsURL+"/v2/wallet/utxos/release?method=POST", nil,
	)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	defer func() {
		_ = conn.Close()
	}()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, reqBody))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	msgType, payload, readErr := conn.ReadMessage()

	// Assert: Verify the generated handler decoded the request body and
	// returned the expected JSON response.
	require.NoError(t, readErr)
	require.Equal(t, websocket.TextMessage, msgType)
	require.JSONEq(
		t, fmt.Sprintf(`{"status":%q}`, releaseStatus), string(payload),
	)
}
