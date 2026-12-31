// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cluster

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-sockaddr"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promslog"
)

func TestClusterJoinAndReconnect(t *testing.T) {
	ip, _ := sockaddr.GetPrivateIP()
	if ip == "" {
		t.Skipf("skipping tests because no private IP address can be found")
		return
	}
	t.Run("TestJoinLeave", testJoinLeave)
	t.Run("TestReconnect", testReconnect)
	t.Run("TestRemoveFailedPeers", testRemoveFailedPeers)
	t.Run("TestInitiallyFailingPeers", testInitiallyFailingPeers)
	t.Run("TestTLSConnection", testTLSConnection)
	t.Run("TestRandomPeerNames", func(t *testing.T) { testPeerNames(t, "", "") })
	t.Run("TestSetPeerNames", func(t *testing.T) { testPeerNames(t, "peer1", "peer2") })
	t.Run("TestDuplicatePeerNames", func(t *testing.T) { testPeerNames(t, "peer", "peer") })
}

func testJoinLeave(t *testing.T) {
	logger := promslog.NewNopLogger()
	p, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p)
	err = p.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	require.False(t, p.Ready())
	{
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.Equal(t, context.Canceled, p.WaitReady(ctx))
	}
	require.Equal(t, "settling", p.Status())
	go p.Settle(context.Background(), 0*time.Second)
	require.NoError(t, p.WaitReady(context.Background()))
	require.Equal(t, "ready", p.Status())

	// Create the peer who joins the first.
	p2, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{p.Self().Address()},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p2)
	err = p2.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	go p2.Settle(context.Background(), 0*time.Second)
	require.NoError(t, p2.WaitReady(context.Background()))

	require.Eventually(t, func() bool { return p.ClusterSize() == 2 }, 5*time.Second, time.Second)
	p2.Leave(0 * time.Second)
	require.Eventually(t, func() bool { return p.ClusterSize() == 1 }, 5*time.Second, time.Second)
	require.Len(t, p.failedPeers, 1)
	require.Equal(t, p2.Self().Address(), p.peers[p2.Self().Address()].Address())
	require.Equal(t, p2.Name(), p.failedPeers[0].Name)
}

func testReconnect(t *testing.T) {
	logger := promslog.NewNopLogger()
	p, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p)
	err = p.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	go p.Settle(context.Background(), 0*time.Second)
	require.NoError(t, p.WaitReady(context.Background()))

	p2, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p2)
	err = p2.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	go p2.Settle(context.Background(), 0*time.Second)
	require.NoError(t, p2.WaitReady(context.Background()))

	p.peerJoin(p2.Self())
	p.peerLeave(p2.Self())

	require.Equal(t, 1, p.ClusterSize())
	require.Len(t, p.failedPeers, 1)

	p.reconnect()

	require.Equal(t, 2, p.ClusterSize())
	require.Empty(t, p.failedPeers)
	require.Equal(t, StatusAlive, p.peers[p2.Self().Address()].status)
}

func testRemoveFailedPeers(t *testing.T) {
	logger := promslog.NewNopLogger()
	p, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p)
	err = p.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	n := p.Self()

	now := time.Now()
	p1 := peer{
		status:    StatusFailed,
		leaveTime: now,
		Node:      n,
	}
	p2 := peer{
		status:    StatusFailed,
		leaveTime: now.Add(-time.Hour),
		Node:      n,
	}
	p3 := peer{
		status:    StatusFailed,
		leaveTime: now.Add(30 * -time.Minute),
		Node:      n,
	}
	p.failedPeers = []peer{p1, p2, p3}

	p.removeFailedPeers(30 * time.Minute)
	require.Len(t, p.failedPeers, 1)
	require.Equal(t, p1, p.failedPeers[0])
}

func testInitiallyFailingPeers(t *testing.T) {
	logger := promslog.NewNopLogger()
	myAddr := "1.2.3.4:5000"
	peerAddrs := []string{myAddr, "2.3.4.5:5000", "3.4.5.6:5000", "foo.example.com:5000"}
	p, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p)
	err = p.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)

	p.setInitialFailed(peerAddrs, myAddr)

	// We shouldn't have added "our" bind addr and the FQDN address to the
	// failed peers list.
	require.Len(t, p.failedPeers, len(peerAddrs)-2)
	for _, addr := range peerAddrs {
		if addr == myAddr || addr == "foo.example.com:5000" {
			continue
		}

		pr, ok := p.peers[addr]
		require.True(t, ok)
		require.Equal(t, StatusFailed.String(), pr.status.String())
		require.Equal(t, addr, pr.Address())
		expectedLen := len(p.failedPeers) - 1
		p.peerJoin(pr.Node)
		require.Len(t, p.failedPeers, expectedLen)
	}
}

func testTLSConnection(t *testing.T) {
	logger := promslog.NewNopLogger()
	tlsTransportConfig1, err := GetTLSTransportConfig("./testdata/tls_config_node1.yml")
	require.NoError(t, err)
	p1, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		tlsTransportConfig1,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p1)
	err = p1.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	require.False(t, p1.Ready())
	require.Equal(t, "settling", p1.Status())
	go p1.Settle(context.Background(), 0*time.Second)
	p1.WaitReady(context.Background())
	require.Equal(t, "ready", p1.Status())

	// Create the peer who joins the first.
	tlsTransportConfig2, err := GetTLSTransportConfig("./testdata/tls_config_node2.yml")
	require.NoError(t, err)
	p2, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{p1.Self().Address()},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		tlsTransportConfig2,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	require.NotNil(t, p2)
	err = p2.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	go p2.Settle(context.Background(), 0*time.Second)
	p2.WaitReady(context.Background())
	require.Equal(t, "ready", p2.Status())

	require.Eventually(t, func() bool { return p1.ClusterSize() == 2 }, 5*time.Second, time.Second)
	p2.Leave(0 * time.Second)
	require.Eventually(t, func() bool { return p1.ClusterSize() == 1 }, 5*time.Second, time.Second)
	require.Len(t, p1.failedPeers, 1)
	require.Equal(t, p2.Self().Address(), p1.peers[p2.Self().Address()].Address())
	require.Equal(t, p2.Name(), p1.failedPeers[0].Name)
}

func testPeerNames(t *testing.T, name1, name2 string) {
	t.Helper()
	logger := promslog.NewNopLogger()
	p1, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		name1,
	)
	require.NoError(t, err)
	require.NotNil(t, p1)
	err = p1.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	require.False(t, p1.Ready())
	{
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.Equal(t, context.Canceled, p1.WaitReady(ctx))
	}
	require.Equal(t, "settling", p1.Status())
	go p1.Settle(context.Background(), 0*time.Second)
	require.NoError(t, p1.WaitReady(context.Background()))
	require.Equal(t, "ready", p1.Status())

	// Create the peer who joins the first.
	p2, err := Create(
		logger,
		prometheus.NewRegistry(),
		"127.0.0.1:0",
		"",
		[]string{p1.Self().Address()},
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		DefaultTCPTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		name2,
	)
	require.NoError(t, err)
	require.NotNil(t, p2)
	err = p2.Join(
		DefaultReconnectInterval,
		DefaultReconnectTimeout,
	)
	require.NoError(t, err)
	go p2.Settle(context.Background(), 0*time.Second)
	require.NoError(t, p2.WaitReady(context.Background()))

	if name1 != name2 {
		require.Eventually(t, func() bool { return p1.ClusterSize() == 2 }, 5*time.Second, time.Second)
		require.Eventually(t, func() bool { return p2.ClusterSize() == 2 }, 5*time.Second, time.Second)
		require.NotEqual(t, p1.Name(), p2.Name(), "peers should have different names")
	}
}

// recordingState is a State that serializes to a fixed payload and records the
// payloads merged into it.
type recordingState struct {
	payload []byte

	mtx    sync.Mutex
	merged []string
}

func (s *recordingState) MarshalBinary() ([]byte, error) { return s.payload, nil }

func (s *recordingState) Merge(b []byte) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.merged = append(s.merged, string(b))
	return nil
}

func (s *recordingState) Merged() []string {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return slices.Clone(s.merged)
}

// newJoinTestPeer creates a peer on 127.0.0.1 with the given initial peers and
// a "test" state that serializes to payload. The peer leaves and shuts down
// when the test ends.
func newJoinTestPeer(t *testing.T, knownPeers []string, tcpTimeout time.Duration, payload string) (*Peer, *recordingState) {
	t.Helper()
	reg := prometheus.NewRegistry()
	p, err := Create(
		promslog.NewNopLogger(),
		reg,
		"127.0.0.1:0",
		"",
		knownPeers,
		true,
		DefaultPushPullInterval,
		DefaultGossipInterval,
		tcpTimeout,
		DefaultResolvePeersTimeout,
		DefaultProbeTimeout,
		DefaultProbeInterval,
		nil,
		false,
		"",
		"",
	)
	require.NoError(t, err)
	s := &recordingState{payload: []byte(payload)}
	p.AddState("test", s, reg)
	t.Cleanup(func() {
		p.Leave(0)
		p.mlist.Shutdown()
	})
	return p, s
}

// blackhole accepts TCP connections and never writes to them. A memberlist
// push/pull to it blocks until the TCP timeout or until the test closes the
// connection, the same way as a push/pull to a host that stopped answering.
type blackhole struct {
	addr     string
	accepted chan net.Conn
}

func newBlackhole(t *testing.T) *blackhole {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	b := &blackhole{addr: ln.Addr().String(), accepted: make(chan net.Conn, 16)}
	done := make(chan struct{})
	var conns []net.Conn
	var mtx sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mtx.Lock()
			conns = append(conns, c)
			mtx.Unlock()
			select {
			case b.accepted <- c:
			case <-done:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		ln.Close()
		mtx.Lock()
		defer mtx.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	return b
}

// waitConn returns the next connection accepted by the blackhole.
func (b *blackhole) waitConn(t *testing.T, timeout time.Duration) net.Conn {
	t.Helper()
	select {
	case c := <-b.accepted:
		return c
	case <-time.After(timeout):
		require.FailNow(t, "no connection to the unreachable peer", "addr %s, waited %s", b.addr, timeout)
		return nil
	}
}

// refusedAddr returns a local address where nothing listens.
func refusedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// joinAsync runs p.Join in a goroutine and returns a channel that receives
// its result.
func joinAsync(p *Peer) <-chan error {
	done := make(chan error, 1)
	go func() { done <- p.Join(0, 0) }()
	return done
}

// joinTestTCPTimeout is longer than any wait in the tests below, so a
// push/pull to a blackhole only ends when the test closes the connection.
const joinTestTCPTimeout = time.Minute

// TestJoinUnreachablePeersConcurrently checks that Join contacts all initial
// peers at the same time instead of waiting for one unreachable peer before
// contacting the next one.
func TestJoinUnreachablePeersConcurrently(t *testing.T) {
	t.Parallel()

	holes := []*blackhole{newBlackhole(t), newBlackhole(t), newBlackhole(t)}
	addrs := make([]string, 0, len(holes))
	for _, b := range holes {
		addrs = append(addrs, b.addr)
	}
	p, _ := newJoinTestPeer(t, addrs, joinTestTCPTimeout, "")

	done := joinAsync(p)

	// All unreachable peers are contacted while none of them has answered.
	conns := make([]net.Conn, 0, len(holes))
	for _, b := range holes {
		conns = append(conns, b.waitConn(t, 10*time.Second))
	}
	select {
	case err := <-done:
		require.FailNow(t, "Join returned before the unreachable peers failed", "err: %v", err)
	default:
	}

	for _, c := range conns {
		require.NoError(t, c.Close())
	}
	select {
	case err := <-done:
		require.Error(t, err)
		for _, addr := range addrs {
			require.ErrorContains(t, err, "failed to join "+addr)
		}
	case <-time.After(10 * time.Second):
		require.FailNow(t, "Join did not return after the unreachable peers failed")
	}
	require.Equal(t, 1, p.ClusterSize())
}

// TestJoinReachablePeerNotDelayedByUnreachable checks that the state of a
// reachable peer is merged while an unreachable peer is still being contacted,
// whatever their order, and that Join still waits for the unreachable peer.
func TestJoinReachablePeerNotDelayedByUnreachable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		liveFirst bool
	}{
		{name: "live peer first", liveFirst: true},
		{name: "unreachable peer first", liveFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			live, _ := newJoinTestPeer(t, nil, joinTestTCPTimeout, "live")
			require.NoError(t, live.Join(0, 0))
			hole := newBlackhole(t)

			addrs := []string{hole.addr, live.Self().Address()}
			if tc.liveFirst {
				addrs = []string{live.Self().Address(), hole.addr}
			}
			p, s := newJoinTestPeer(t, addrs, joinTestTCPTimeout, "joining")

			done := joinAsync(p)

			conn := hole.waitConn(t, 10*time.Second)
			require.Eventually(t, func() bool {
				return slices.Contains(s.Merged(), "live")
			}, 10*time.Second, 10*time.Millisecond, "state of the live peer was not merged")

			// Join waits for every initial peer, as before.
			select {
			case err := <-done:
				require.FailNow(t, "Join returned before the unreachable peer failed", "err: %v", err)
			default:
			}

			require.NoError(t, conn.Close())
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				require.FailNow(t, "Join did not return after the unreachable peer failed")
			}
			require.Equal(t, 2, p.ClusterSize())
		})
	}
}

// TestJoinMergesStateOfAllPeers checks that Join returns only after the state
// of every reachable peer has been merged.
func TestJoinMergesStateOfAllPeers(t *testing.T) {
	t.Parallel()

	const nPeers = 5
	var (
		addrs []string
		want  []string
	)
	for i := range nPeers {
		payload := fmt.Sprintf("peer-%d", i)
		live, _ := newJoinTestPeer(t, nil, DefaultTCPTimeout, payload)
		require.NoError(t, live.Join(0, 0))
		addrs = append(addrs, live.Self().Address())
		want = append(want, payload)
	}
	p, s := newJoinTestPeer(t, addrs, DefaultTCPTimeout, "joining")

	require.NoError(t, p.Join(0, 0))
	require.Subset(t, s.Merged(), want)
	require.Equal(t, nPeers+1, p.ClusterSize())
}

// TestJoinPeersResultMatchesMemberlist checks that joinPeers returns the same
// count and error as memberlist.Join for the same addresses.
func TestJoinPeersResultMatchesMemberlist(t *testing.T) {
	t.Parallel()

	live1, _ := newJoinTestPeer(t, nil, DefaultTCPTimeout, "live1")
	require.NoError(t, live1.Join(0, 0))
	live2, _ := newJoinTestPeer(t, nil, DefaultTCPTimeout, "live2")
	require.NoError(t, live2.Join(0, 0))
	l1, l2 := live1.Self().Address(), live2.Self().Address()
	r1, r2 := refusedAddr(t), refusedAddr(t)
	const invalid = "127.0.0.1:notaport"

	for _, tc := range []struct {
		name   string
		addrs  []string
		wantN  int
		wantOK bool
	}{
		{name: "no peers", addrs: nil, wantN: 0, wantOK: true},
		{name: "one refused", addrs: []string{r1}, wantN: 0},
		{name: "refused and invalid", addrs: []string{r1, invalid, r2}, wantN: 0},
		{name: "refused then live", addrs: []string{r1, l1}, wantN: 1, wantOK: true},
		{name: "live then refused", addrs: []string{l1, r1}, wantN: 1, wantOK: true},
		{name: "two live", addrs: []string{l1, l2}, wantN: 2, wantOK: true},
		{name: "same live twice", addrs: []string{l1, l1}, wantN: 2, wantOK: true},
		{name: "own address", addrs: []string{"self"}, wantN: 1, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p, _ := newJoinTestPeer(t, nil, DefaultTCPTimeout, "joining")
			addrs := slices.Clone(tc.addrs)
			for i, a := range addrs {
				if a == "self" {
					addrs[i] = p.Self().Address()
				}
			}

			gotN, gotErr := p.joinPeers(addrs)
			wantN, wantErr := p.mlist.Join(addrs)

			require.Equal(t, tc.wantN, wantN, "memberlist.Join count")
			require.Equal(t, wantN, gotN)
			if tc.wantOK {
				require.NoError(t, wantErr)
				require.NoError(t, gotErr)
				return
			}
			require.Error(t, wantErr)
			require.EqualError(t, gotErr, wantErr.Error())
		})
	}
}
