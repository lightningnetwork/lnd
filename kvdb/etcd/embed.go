//go:build kvdb_etcd
// +build kvdb_etcd

package etcd

import (
	"fmt"
	"net/url"
	"time"

	"go.etcd.io/etcd/server/v3/embed"
)

const (
	// readyTimeout is the time until the embedded etcd instance should start.
	readyTimeout = 10 * time.Second

	// defaultNamespace is the namespace we'll use in our embedded etcd
	// instance. Since it is only used for testing, we'll use the namespace
	// name "test/" for this. Note that the namespace can be any string,
	// the trailing / is not required.
	defaultNamespace = "test/"
)

// NewEmbeddedEtcdInstance creates an embedded etcd instance for testing,
// listening on random open ports. Returns the backend config and a cleanup
// func that will stop the etcd instance.
func NewEmbeddedEtcdInstance(path string, clientPort, peerPort uint16,
	logFile string) (*Config, func(), error) {

	cfg := embed.NewConfig()
	cfg.Dir = path

	// To ensure that we can submit large transactions.
	cfg.MaxTxnOps = 16384
	cfg.MaxRequestBytes = 16384 * 1024
	cfg.Logger = "zap"
	if logFile != "" {
		cfg.LogLevel = "info"
		cfg.LogOutputs = []string{logFile}
	} else {
		cfg.LogLevel = "error"
	}

	// Pass port 0 directly when unspecified so embed.StartEtcd atomically
	// binds OS-assigned ephemeral ports without a close-then-rebind race.
	clientURL := fmt.Sprintf("127.0.0.1:%d", clientPort)
	peerURL := fmt.Sprintf("127.0.0.1:%d", peerPort)
	cfg.ListenClientUrls = []url.URL{{Host: clientURL}}
	cfg.ListenPeerUrls = []url.URL{{Host: peerURL}}

	etcd, err := embed.StartEtcd(cfg)
	if err != nil {
		return nil, nil, err
	}

	select {
	case <-etcd.Server.ReadyNotify():
	case <-time.After(readyTimeout):
		etcd.Close()
		return nil, nil,
			fmt.Errorf("etcd failed to start after: %v", readyTimeout)
	}

	// embed.StartEtcd populates one entry in etcd.Clients per configured
	// ListenClientUrls address before returning without error, giving the
	// actual bound address when clientPort is 0.
	connConfig := &Config{
		Host:               "http://" + etcd.Clients[0].Addr().String(),
		InsecureSkipVerify: true,
		Namespace:          defaultNamespace,
		MaxMsgSize:         int(cfg.MaxRequestBytes),
	}

	return connConfig, func() {
		etcd.Close()
	}, nil
}
