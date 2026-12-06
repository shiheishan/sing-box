//go:build quotadev

package quota

// A local quota portal for frontend work: the real portal code, fed with
// made-up data (30 days of history, saved nodes, split groups, live
// connections), so the Svelte app in web/ can run without a sing-box
// server. Start it with web/dev-mock.sh, or by hand:
//
//	go test -tags quotadev ./service/quota -run TestDevServer -timeout 0 -v
//
// QUOTA_DEV_ADDR sets the address (default 127.0.0.1:8090).

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
)

var devHourWeight = []float64{0.2, 0.15, 0.1, 0.1, 0.1, 0.15, 0.3, 0.6, 0.8, 0.9, 1, 1, 0.9, 1, 1, 1, 1.1, 1.2, 1.5, 1.7, 1.8, 1.7, 1.2, 0.6}

func devSeeded(seed uint32) func() float64 {
	a := seed
	return func() float64 {
		a += 0x6d2b79f5
		t := a
		t = (t ^ (t >> 15)) * (t | 1)
		t ^= t + (t^(t>>7))*(t|61)
		return float64(t^(t>>14)) / 4294967296
	}
}

// devHours is one day's usage in MB per hour: about 3 GB on weekdays and
// 5 GB at weekends, now and then a quiet day or a big download.
func devHours(day int64) []float64 {
	rand := devSeeded(uint32(day * 7919))
	base := 3000.0
	if wd := (day + 4) % 7; wd == 0 || wd == 6 {
		base = 5200
	}
	total := base * (0.4 + 1.2*rand())
	if rand() < 0.08 {
		total *= 0.15
	}
	if rand() < 0.07 {
		total += 12000 + 8000*rand()
	}
	var sum float64
	for _, w := range devHourWeight {
		sum += w
	}
	out := make([]float64, 24)
	for i, w := range devHourWeight {
		out[i] = math.Round(total*w/sum*10) / 10
	}
	return out
}

func TestDevServer(t *testing.T) {
	const inbound, user = "trojan-in", "Baiannai"
	addr := os.Getenv("QUOTA_DEV_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	dir := t.TempDir()
	store, err := OpenHistory(filepath.Join(dir, "history.db"), 0)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	m.AddUser(inbound, adapter.QuotaUser{
		Name: user, QuotaBytes: 200 << 30,
		Method: "2022-blake3-aes-128-gcm", ServerPassword: "c2VydmVyLXBhc3N3b3JkMTI=", UserPassword: "dXNlci1wYXNzd29yZDEyMzQ=",
		SubscriptionServer: "hk.example.com", SubscriptionPort: 8443,
	})
	m.SetHistory(store)
	m.SetResetDay(1)

	// History: 30 days up to now, in Beijing time.
	now := time.Now().In(quotaLocation)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, quotaLocation)
	cycleStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, quotaLocation)
	todayIdx := (today.Unix() + 8*3600) / 86400
	up, down := store.Counters(HistoryDimensions{InboundTag: inbound, UserName: user})
	var cycleBytes int64
	for d := 29; d >= 0; d-- {
		day := today.AddDate(0, 0, -d)
		for h, mb := range devHours(todayIdx - int64(d)) {
			at := day.Add(time.Duration(h)*time.Hour + 10*time.Minute)
			if !at.Before(now) {
				break
			}
			b := int64(mb * 1_000_000)
			if b == 0 {
				continue
			}
			store.lastFlush = at.Add(-time.Minute)
			up.Add(b * 8 / 100)
			down.Add(b - b*8/100)
			if err := store.Flush(at); err != nil {
				t.Fatal(err)
			}
			if !day.Before(cycleStart) {
				cycleBytes += b
			}
		}
	}
	state := m.userState(inbound, user)
	state.Uplink.Store(cycleBytes * 8 / 100)
	state.Downlink.Store(cycleBytes - cycleBytes*8/100)
	state.ExpiresAt = time.Date(now.Year(), now.Month()+1, 11, 0, 0, 0, 0, quotaLocation)

	// Saved nodes.
	if err := writeMemberProfiles(dir, &memberProfiles{InboundTag: inbound, UserName: user, Active: "hk01", Profiles: []outboundProfile{
		{ID: "hk01", Name: "香港 01", Server: "hk01.example.net", ServerPort: 8388, Method: "2022-blake3-aes-128-gcm", Password: "aGVsbG8td29ybGQtMTIzNA=="},
		{ID: "jp02", Name: "日本 02", Server: "jp02.example.net", ServerPort: 8388, Method: "aes-256-gcm", Password: "secret"},
	}}); err != nil {
		t.Fatal(err)
	}

	// Split groups, and the server outbounds members may pick for them.
	router := &ruleSetRouter{sets: map[string]adapter.RuleSet{
		"geosite-ai":       inlineSuffixSet(t, "geosite-ai", "openai.com", "chatgpt.com", "claude.ai", "anthropic.com"),
		"geosite-youtube":  inlineSuffixSet(t, "geosite-youtube", "youtube.com", "googlevideo.com", "ytimg.com"),
		"geosite-telegram": inlineSuffixSet(t, "geosite-telegram", "telegram.org", "t.me"),
		"geosite-github":   inlineSuffixSet(t, "geosite-github", "github.com", "githubusercontent.com"),
	}}
	splitter, err := newSplitClassifier(router, []option.QuotaSplitGroup{
		{ID: "ai", Name: "AI", Icon: "ai", RuleSet: []string{"geosite-ai"}, Outbounds: []string{"us-out", "sg-out"}},
		{ID: "youtube", Name: "YouTube", Icon: "youtube", RuleSet: []string{"geosite-youtube"}, Outbounds: []string{"hk-out", "sg-out"}},
		{ID: "telegram", Name: "Telegram", Icon: "telegram", RuleSet: []string{"geosite-telegram"}},
		{ID: "github", Name: "GitHub", Icon: "github", RuleSet: []string{"geosite-github"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := splitter.start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(splitter.close)
	m.SetSplitClassifier(splitter)

	h := &portalOutbound{
		ctx:                           context.Background(),
		logger:                        log.NewNOPFactory().NewLogger("quota-portal"),
		manager:                       m,
		memberOutboundConfigDirectory: dir,
		reload:                        func() {},
		splitter:                      splitter,
		outboundManager: &tagOutbounds{byTag: map[string]adapter.Outbound{
			"hk-out": &typedOutbound{kind: C.TypeShadowsocks, tag: "hk-out"},
			"sg-out": &typedOutbound{kind: C.TypeShadowsocks, tag: "sg-out"},
			"us-out": &typedOutbound{kind: C.TypeShadowsocks, tag: "us-out"},
		}},
		buildOutbound: func(_, _ string, profile *outboundProfile) (adapter.Outbound, error) {
			return &typedOutbound{kind: C.TypeShadowsocks, tag: profile.Name}, nil
		},
		// Testing a node: hosts with "down" in them fail, others answer
		// in 40 to 240 ms.
		memberOutboundConnectivityTester: func(_ context.Context, _, server string, _ int, _, _ string, _, _ bool) (uint16, error) {
			time.Sleep(300 * time.Millisecond)
			for i := 0; i+4 <= len(server); i++ {
				if server[i:i+4] == "down" {
					return 0, errors.New("connection refused")
				}
			}
			return uint16(40 + time.Now().UnixNano()%200), nil
		},
	}
	h.checkSplitOutbounds()

	// Connections: some stay open and keep moving bytes, some close.
	type target struct {
		host       string
		port       uint16
		outbound   string
		rate       int // bytes a second while open
		closeAfter bool
	}
	targets := []target{
		{"www.google.com", 443, "hk-out", 4_000, false},
		{"rr4---sn-i3belney.googlevideo.com", 443, "hk-out", 600_000, false},
		{"i.ytimg.com", 443, "hk-out", 40_000, false},
		{"github.com", 443, "direct", 8_000, false},
		{"objects.githubusercontent.com", 443, "direct", 200_000, false},
		{"api.telegram.org", 443, "hk-out", 3_000, false},
		{"chatgpt.com", 443, "us-out", 12_000, false},
		{"claude.ai", 443, "us-out", 9_000, false},
		{"x.com", 443, "hk-out", 20_000, false},
		{"www.notion.so", 443, "hk-out", 2_000, false},
		{"play.googleapis.com", 443, "hk-out", 0, true},
		{"cp.cloudflare.com", 80, "direct", 0, true},
		{"api.github.com", 443, "direct", 0, true},
		{"www.youtube.com", 443, "hk-out", 0, true},
		{"m.youtube.com", 443, "hk-out", 0, true},
		{"studio.youtube.com", 443, "hk-out", 0, true},
		{"rr2---sn-a5mekn6s.googlevideo.com", 443, "hk-out", 0, true},
		{"api.openai.com", 443, "us-out", 0, true},
		{"api.anthropic.com", 443, "us-out", 0, true},
		{"console.anthropic.com", 443, "us-out", 0, true},
		{"raw.githubusercontent.com", 443, "direct", 0, true},
		{"avatars.githubusercontent.com", 443, "direct", 0, true},
		{"codeload.github.com", 443, "direct", 0, true},
	}
	var live []net.Conn
	var rates []int
	for _, tg := range targets {
		client, server := net.Pipe()
		md := adapter.InboundContext{Inbound: inbound, User: user, Domain: tg.host, Destination: M.ParseSocksaddrHostPort(tg.host, tg.port)}
		conn := m.RoutedConnection(context.Background(), server, md, nil, fakeOutbound{tag: tg.outbound, typ: C.TypeShadowsocks})
		go io.Copy(io.Discard, client)
		go io.Copy(io.Discard, conn)
		conn.Write(make([]byte, 50_000+len(tg.host)*20_000))
		client.Write(make([]byte, 5_000+len(tg.host)*1_000))
		if tg.closeAfter {
			conn.Close()
			client.Close()
			continue
		}
		live = append(live, conn)
		rates = append(rates, tg.rate)
	}
	go func() {
		for range time.Tick(time.Second) {
			for i, c := range live {
				if rates[i] > 0 {
					c.Write(make([]byte, rates[i]))
				}
			}
		}
	}()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("quota portal mock serving on http://" + addr)
	for {
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		go h.serveHTTP(c, inbound, user)
	}
}
