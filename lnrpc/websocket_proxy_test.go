package lnrpc

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// TestForwardHeaders makes sure the headers of an incoming WebSocket request
// are forwarded to the upstream HTTP request correctly. That includes the
// special Sec-Websocket-Protocol field, which browsers use to transport header
// fields they aren't allowed to set on a WebSocket request directly.
func TestForwardHeaders(t *testing.T) {
	t.Parallel()

	const macaroon = "0201036c6e6402eb01030a10"

	testCases := []struct {
		name     string
		source   http.Header
		expected http.Header
	}{{
		name:     "no headers",
		source:   http.Header{},
		expected: http.Header{},
	}, {
		name: "allowed header is forwarded",
		source: http.Header{
			"Grpc-Metadata-Macaroon": []string{macaroon},
		},
		expected: http.Header{
			"Grpc-Metadata-Macaroon": []string{macaroon},
		},
	}, {
		name: "disallowed header is dropped",
		source: http.Header{
			"Authorization": []string{"Bearer foo"},
		},
		expected: http.Header{},
	}, {
		name: "macaroon in protocol field is forwarded",
		source: http.Header{
			HeaderWebSocketProtocol: []string{
				"Grpc-Metadata-Macaroon+" + macaroon,
			},
		},
		expected: http.Header{
			"Grpc-Metadata-Macaroon": []string{macaroon},
		},
	}, {
		// A client is free to send the protocol name without the
		// delimiter and value. There is nothing to forward in that
		// case, and we must not attempt to read a value that isn't
		// there.
		name: "protocol field without delimiter is ignored",
		source: http.Header{
			HeaderWebSocketProtocol: []string{
				"Grpc-Metadata-Macaroon",
			},
		},
		expected: http.Header{},
	}, {
		name: "unknown protocol field is ignored",
		source: http.Header{
			HeaderWebSocketProtocol: []string{"some-protocol"},
		},
		expected: http.Header{},
	}, {
		// The protocol field is a comma separated list, so a bare
		// allowed protocol name must not be able to borrow the value
		// of a different sub protocol in the same list.
		name: "bare allowed protocol followed by valued protocol",
		source: http.Header{
			HeaderWebSocketProtocol: []string{
				"Grpc-Metadata-Macaroon,other+value",
			},
		},
		expected: http.Header{},
	}, {
		// An allowed protocol is forwarded no matter where in the
		// list it appears.
		name: "allowed protocol in list is forwarded",
		source: http.Header{
			HeaderWebSocketProtocol: []string{
				"other+value, Grpc-Metadata-Macaroon+" +
					macaroon,
			},
		},
		expected: http.Header{
			"Grpc-Metadata-Macaroon": []string{macaroon},
		},
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			target := http.Header{}
			forwardHeaders(tc.source, target)

			require.Equal(t, tc.expected, target)
		})
	}
}

// TestWebSocketProxyReadLimit makes sure the proxy refuses incoming WebSocket
// messages that are larger than MaxWsMsgSize instead of reading them into
// memory in full.
func TestWebSocketProxyReadLimit(t *testing.T) {
	t.Parallel()

	// The backend just blocks until the request is cancelled. The
	// oversized message should never make it this far.
	backend := http.HandlerFunc(
		func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		},
	)

	server := httptest.NewServer(NewWebSocketProxy(
		backend, btclog.Disabled, 0, 0, nil,
	))
	defer server.Close()

	url := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, resp, err := websocket.DefaultDialer.Dial(url, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, resp.Body.Close())
		require.NoError(t, conn.Close())
	}()

	// A message within the limit is accepted and forwarded.
	err = conn.WriteMessage(websocket.TextMessage, make([]byte, 1024))
	require.NoError(t, err)

	// One byte over the limit must not be. We don't assert on the write
	// error, since the proxy may tear the connection down while we're
	// still writing.
	_ = conn.WriteMessage(
		websocket.TextMessage, make([]byte, MaxWsMsgSize+1),
	)

	// The deadline is what keeps a regression from turning into a hang:
	// without a read limit the proxy buffers the oversized payload and
	// forwards it, so nothing ever closes the connection and this read
	// would block forever.
	err = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	require.NoError(t, err)

	// We don't assert on the exact close code. The server writes a
	// "message too big" close frame, but it then closes a connection with
	// several megabytes still unread, so the client may see a reset
	// instead. Either is a rejection; a timeout is not.
	// Note that gorilla replaces a timeout with an error type of its own
	// that doesn't wrap the original, so this has to go through net.Error
	// rather than os.ErrDeadlineExceeded.
	_, _, err = conn.ReadMessage()
	require.Error(t, err)

	var netErr net.Error
	timedOut := errors.As(err, &netErr) && netErr.Timeout()
	require.False(
		t, timedOut,
		"connection stayed open, oversized message was accepted",
	)
}

// TestWebSocketProxyBodylessStreamSuccess verifies that bodyless GET and
// DELETE WebSocket requests complete grpc-gateway v2.29.0
// io.Copy(io.Discard, r.Body) drains immediately without waiting for a client
// frame, stream the response, and cancel the upstream request on client close.
func TestWebSocketProxyBodylessStreamSuccess(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		query          string
		expectedMethod string
	}{
		{
			name:           "default GET subscription",
			query:          "",
			expectedMethod: http.MethodGet,
		},
		{
			name:           "method override DELETE stream",
			query:          "?method=DELETE",
			expectedMethod: http.MethodDelete,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Start a backend handler that drains r.Body
			// like grpc-gateway v2.29.0, writes a single JSON
			// event, and waits for request cancellation.
			methodCh := make(chan string, 1)
			copyErrCh := make(chan error, 1)
			upstreamDone := make(chan struct{})
			expectedMsg := `{"result":{"state":"NON_EXISTING"}}`

			backend := http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request) {

				defer close(upstreamDone)

				methodCh <- r.Method
				_, copyErr := io.Copy(io.Discard, r.Body)
				copyErrCh <- copyErr

				_, err := io.WriteString(w, expectedMsg+"\n")
				if err != nil {
					return
				}

				<-r.Context().Done()
			})

			proxy := NewWebSocketProxy(
				backend, btclog.Disabled, 0, 0, nil,
			)
			server := httptest.NewServer(proxy)
			defer server.Close()

			// Act: Connect without writing a frame, read the
			// streamed JSON event, and close the WebSocket cleanly.
			wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
			conn, resp, err := websocket.DefaultDialer.Dial(
				wsURL+tc.query, nil,
			)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, conn.SetReadDeadline(deadline))
			msgType, payload, readErr := conn.ReadMessage()

			closeFrame := websocket.FormatCloseMessage(
				websocket.CloseNormalClosure, "done",
			)
			_ = conn.WriteMessage(
				websocket.CloseMessage, closeFrame,
			)
			require.NoError(t, conn.Close())

			// Assert: Verify the upstream request drained r.Body
			// without error using the expected method, streamed the
			// event, and terminated promptly when the client
			// closed.
			require.NoError(t, readErr)
			require.Equal(t, websocket.TextMessage, msgType)
			require.Equal(t, expectedMsg, string(payload))

			closed := false
			select {
			case <-upstreamDone:
				closed = true
			case <-time.After(5 * time.Second):
			}
			require.True(
				t, closed,
				"timed out waiting for upstream cancellation",
			)
			require.NoError(t, <-copyErrCh)
			require.Equal(t, tc.expectedMethod, <-methodCh)
		})
	}
}

// TestWebSocketProxyMethodOverridePostSuccess verifies that requests
// overridden to POST still forward a client WebSocket message through the
// request pipe with an EOF once the message is sent and return the response.
func TestWebSocketProxyMethodOverridePostSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Expose a backend handler that reads the full POST body to
	// EOF before writing a streamed JSON response and waiting for context
	// cancellation.
	methodCh := make(chan string, 1)
	bodyCh := make(chan string, 1)
	bodyErrCh := make(chan error, 1)
	upstreamDone := make(chan struct{})
	reqPayload := `{"amount":1}`
	respPayload := `{"result":{"ok":true}}`

	backend := http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {

		defer close(upstreamDone)

		methodCh <- r.Method
		bodyBytes, bodyErr := io.ReadAll(r.Body)
		bodyCh <- string(bodyBytes)
		bodyErrCh <- bodyErr

		_, err := io.WriteString(w, respPayload+"\n")
		if err != nil {
			return
		}

		<-r.Context().Done()
	})

	server := httptest.NewServer(NewWebSocketProxy(
		backend, btclog.Disabled, 0, 0, nil,
	))
	defer server.Close()

	// Act: Dial with ?method=POST, send a single JSON frame, read the
	// response frame, and close the WebSocket connection.
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, resp, err := websocket.DefaultDialer.Dial(
		wsURL+"?method=POST", nil,
	)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.NoError(
		t, conn.WriteMessage(websocket.TextMessage, []byte(reqPayload)),
	)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	msgType, payload, readErr := conn.ReadMessage()

	closeFrame := websocket.FormatCloseMessage(
		websocket.CloseNormalClosure, "done",
	)
	_ = conn.WriteMessage(websocket.CloseMessage, closeFrame)
	require.NoError(t, conn.Close())

	// Assert: Verify the upstream received POST, the newline-delimited
	// request body closed cleanly at EOF, and the response reached the
	// client.
	require.NoError(t, readErr)
	require.Equal(t, websocket.TextMessage, msgType)
	require.Equal(t, respPayload, string(payload))

	closed := false
	select {
	case <-upstreamDone:
		closed = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, closed, "timed out waiting for upstream cancellation")
	require.NoError(t, <-bodyErrCh)
	require.Equal(t, http.MethodPost, <-methodCh)
	require.Equal(t, reqPayload+"\n", <-bodyCh)
}

// TestWebSocketProxyBodylessClientFrameIgnoredSuccess verifies that when a
// client sends unsolicited WebSocket frames after a bodyless POST stream drains
// r.Body to io.Discard, the frames are dropped cleanly without stalling or
// cancelling the stream.
func TestWebSocketProxyBodylessClientFrameIgnoredSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Expose a backend that drains r.Body to io.Discard before
	// streaming two JSON responses separated by a gate channel so frames
	// sent after draining are exercised on a live stream.
	sendSecond := make(chan struct{})
	upstreamDone := make(chan struct{})
	firstMsg := `{"result":{"seq":1}}`
	secondMsg := `{"result":{"seq":2}}`

	backend := http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {

		defer close(upstreamDone)

		_, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			return
		}

		if _, err := io.WriteString(w, firstMsg+"\n"); err != nil {
			return
		}

		select {
		case <-sendSecond:
		case <-r.Context().Done():
			return
		}

		if _, err := io.WriteString(w, secondMsg+"\n"); err != nil {
			return
		}

		<-r.Context().Done()
	})

	server := httptest.NewServer(NewWebSocketProxy(
		backend, btclog.Disabled, 0, 0, nil,
	))
	defer server.Close()

	// Act: Dial a bodyless POST route, send an unsolicited frame, read the
	// first streamed message (confirming the discard drain completed), send
	// another frame, read the second message, and close cleanly.
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, resp, err := websocket.DefaultDialer.Dial(
		wsURL+"?method=POST", nil,
	)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	err = conn.WriteMessage(websocket.TextMessage, []byte("{}"))
	require.NoError(t, err)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, payload1, err1 := conn.ReadMessage()
	require.NoError(t, err1)

	err = conn.WriteMessage(websocket.TextMessage, []byte("{}"))
	require.NoError(t, err)
	close(sendSecond)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, payload2, err2 := conn.ReadMessage()

	closeFrame := websocket.FormatCloseMessage(
		websocket.CloseNormalClosure, "done",
	)
	_ = conn.WriteMessage(websocket.CloseMessage, closeFrame)
	require.NoError(t, conn.Close())

	// Assert: Verify both streamed messages arrived intact and the upstream
	// context terminated once the client closed.
	require.Equal(t, firstMsg, string(payload1))
	require.NoError(t, err2)
	require.Equal(t, secondMsg, string(payload2))

	select {
	case <-upstreamDone:
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for upstream cancellation")
	}
}

// TestRequestForwardingReaderWriteToBufferSuccess verifies that copying from a
// requestForwardingReader into a non-discard writer still transfers all bytes
// written before CloseWriter.
func TestRequestForwardingReaderWriteToBufferSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Create a request forwarding pipe and stream a payload into
	// it asynchronously before closing the writer with EOF.
	forwarder := newRequestForwardingReader()
	expected := "forwarded-body\n"
	writeErrCh := make(chan error, 1)

	go func() {
		_, err := forwarder.Write([]byte(expected))
		forwarder.CloseWriter()
		writeErrCh <- err
	}()

	// Act: Copy from the forwarder through io.NopCloser into a real buffer
	// to exercise the non-discard WriteTo fallback path.
	var dst bytes.Buffer
	written, copyErr := io.Copy(&dst, io.NopCloser(forwarder))

	// Assert: Verify all bytes were transferred cleanly without error.
	require.NoError(t, copyErr)
	require.NoError(t, <-writeErrCh)
	require.Equal(t, int64(len(expected)), written)
	require.Equal(t, expected, dst.String())
}

// TestRequestForwardingReaderDiscardUnblocksWriteSuccess verifies that an
// in-flight Write blocked in the pipe when io.Copy(io.Discard, r) runs is
// unblocked and reported as consumed without error, and that subsequent writes
// after discard are also dropped cleanly.
func TestRequestForwardingReaderDiscardUnblocksWriteSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Start a two-byte Write in a goroutine and read only the
	// first byte so the writer is provably blocked mid-write inside the
	// unbuffered pipe before the discard drain runs.
	forwarder := newRequestForwardingReader()
	payload := []byte("{}")

	type writeResult struct {
		n   int
		err error
	}
	resCh := make(chan writeResult, 1)
	go func() {
		n, err := forwarder.Write(payload)
		resCh <- writeResult{n: n, err: err}
	}()

	var firstByte [1]byte
	readN, readErr := forwarder.Read(firstByte[:])
	require.NoError(t, readErr)
	require.Equal(t, 1, readN)

	// Act: Drain the forwarder to io.Discard through io.NopCloser to
	// unblock the in-flight write, then issue a second post-discard write.
	discardedN, discardErr := io.Copy(io.Discard, io.NopCloser(forwarder))

	var firstRes writeResult
	select {
	case firstRes = <-resCh:
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for blocked write to exit")
	}

	secondN, secondErr := forwarder.Write(payload)

	// Assert: Verify the discard drain returned immediately and both the
	// mid-flight and post-discard writes reported the full payload length
	// with nil error.
	require.NoError(t, discardErr)
	require.Zero(t, discardedN)
	require.NoError(t, firstRes.err)
	require.Equal(t, len(payload), firstRes.n)
	require.NoError(t, secondErr)
	require.Equal(t, len(payload), secondN)
}
