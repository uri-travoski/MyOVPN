package controller

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/uri-travoski/MyOVPN/internal/config"
	"github.com/uri-travoski/MyOVPN/internal/core"
)

type recordingSink struct {
	notices []string
}

func (s *recordingSink) OnNotify(title, body string) {
	s.notices = append(s.notices, title+": "+body)
}

func (s *recordingSink) OnStatus(_ core.StatusSnapshot) {}

func TestControllerRefreshAndStatusFromCache(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	cachePath := filepath.Join(tmp, "servers.json")
	regPath := filepath.Join(tmp, "profiles.json")

	speed := int64(50_000_000)
	uptime := int64(3_600_000)
	ping := 20
	sess := 1

	if err := core.SaveServerCache(cachePath, core.CachedServerList{
		FetchedAt: time.Now(),
		Source:    "VPN Gate",
		Servers: []core.Server{
			{
				ID:          "jp-1",
				Source:      "vpngate",
				SourceTag:   "VG",
				CountryCode: "JP",
				CountryName: "Japan",
				IP:          "198.51.100.1",
				SpeedBps:    &speed,
				UptimeMs:    &uptime,
				PingMs:      &ping,
				Sessions:    &sess,
				OVPNText:    "remote 198.51.100.1 443\n",
			},
		},
	}); err != nil {
		t.Fatalf("save cache: %v", err)
	}

	cfg := config.DefaultConfig()
	sink := &recordingSink{}
	ctrl := New(cfg, cfgPath, cachePath, regPath, sink, nil)

	snap := ctrl.Refresh(context.Background(), false)
	if snap.State != core.StateDisconnected {
		t.Fatalf("expected disconnected on startup, got %s", snap.State)
	}
	if len(snap.Countries) != 1 || snap.Countries[0].Code != "JP" {
		t.Fatalf("expected JP in countries, got %+v", snap.Countries)
	}

	ctrl.notify("MyOVPN", "Test notice")
	snap2 := ctrl.Status()
	if snap2.Notice == nil || snap2.Notice.Seq != 1 || snap2.Notice.Body != "Test notice" {
		t.Fatalf("expected notice seq=1 in status snapshot, got %+v", snap2.Notice)
	}
}

func TestProbeAndRankPoolSkipsDeadTCPAndBoostsGoodIPs(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	livePort := ln.Addr().(*net.TCPAddr).Port

	// Pick an unused closed TCP port
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen2: %v", err)
	}
	deadPort := deadLn.Addr().(*net.TCPAddr).Port
	_ = deadLn.Close()

	ctrl := New(nil, "", "", "", nil, nil)
	pool := []core.Server{
		{ID: "dead-tcp", IP: "127.0.0.1", Port: &deadPort, Proto: "tcp", Score: 100},
		{ID: "udp-ok", IP: "127.0.0.2", Proto: "udp", Score: 80},
		{ID: "live-tcp", IP: "127.0.0.1", Port: &livePort, Proto: "tcp", Score: 60},
	}

	out := ctrl.probeAndRankPool(context.Background(), pool, 3)
	if len(out) != 3 {
		t.Fatalf("expected 3 servers, got %d", len(out))
	}
	if out[2].ID != "dead-tcp" {
		t.Fatalf("expected unreachable TCP server pushed to back, got order: %s, %s, %s", out[0].ID, out[1].ID, out[2].ID)
	}

	// Recording live-tcp IP as a known-good IP must promote it first
	ctrl.recordGoodIP("127.0.0.1")
	out2 := ctrl.probeAndRankPool(context.Background(), pool, 3)
	if out2[0].ID != "live-tcp" {
		t.Fatalf("expected known-good reachable TCP server first, got %s", out2[0].ID)
	}
}
