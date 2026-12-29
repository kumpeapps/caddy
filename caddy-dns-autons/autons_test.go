package autons

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	cloudns "github.com/caddy-dns/cloudns"
	powerdns "github.com/caddy-dns/powerdns"
	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/libdns/libdns"
)

func TestTemplatesMatchCurrentAndFutureNameservers(t *testing.T) {
	p := testProvider()
	cloudNS := []string{
		"pns31.kumpedns.us",
		"pns32.kumpedns.us",
		"pns33.kumpedns.us",
		"pns34.kumpedns.us",
		"pns35.kumpedns.us",
	}
	kumpeNS := []string{
		"ns11.kumpedns.us",
		"ns12.kumpedns.us",
		"ns10.kumpedns.us",
		"ns13.kumpedns.us",
		"ns14.kumpedns.us",
	}

	for _, host := range cloudNS {
		got, _, err := p.selectDelegate([]string{strings.ToUpper(host) + "."})
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		if got.name != "cloudns" {
			t.Fatalf("%s selected %s", host, got.name)
		}
	}
	for _, host := range kumpeNS {
		got, _, err := p.selectDelegate([]string{host})
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		if got.name != "powerdns" {
			t.Fatalf("%s selected %s", host, got.name)
		}
	}
}

func TestNameserverProviderSelection(t *testing.T) {
	p := testProvider()
	cases := []struct {
		name  string
		hosts []string
		want  string
	}{
		{name: "pns only", hosts: []string{"pns31.kumpedns.us", "pns32.kumpedns.us"}, want: "cloudns"},
		{name: "pns and ns", hosts: []string{"pns31.kumpedns.us", "ns11.kumpedns.us", "pns32.kumpedns.us", "ns12.kumpedns.us"}, want: "cloudns"},
		{name: "ns only", hosts: []string{"ns10.kumpedns.us", "ns11.kumpedns.us", "ns12.kumpedns.us", "ns13.kumpedns.us"}, want: "powerdns"},
	}
	for _, tc := range cases {
		got, _, err := p.selectDelegate(tc.hosts)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.name != tc.want {
			t.Fatalf("%s selected %s, want %s", tc.name, got.name, tc.want)
		}
	}
}

func TestUnmatchedNameserversFail(t *testing.T) {
	_, _, err := testProvider().selectDelegate([]string{"ns1.example.net"})
	if err == nil || !strings.Contains(err.Error(), "ns1.example.net") || !strings.Contains(err.Error(), "pns*.kumpedns.us") {
		t.Fatalf("expected template mismatch details, got %v", err)
	}
}

func TestPartialNameserverMatchFails(t *testing.T) {
	_, _, err := testProvider().selectDelegate([]string{"pns31.kumpedns.us", "ns1.example.net"})
	if err == nil || !strings.Contains(err.Error(), "not covered") || !strings.Contains(err.Error(), "ns1.example.net") {
		t.Fatalf("expected partial delegation error, got %v", err)
	}
}

func TestCloudNSCertificateFollowsMoveToKumpedns(t *testing.T) {
	p := testProvider()
	cloud := &fakeDNS{}
	kumpe := &fakeDNS{}
	p.loaded[0].appender = cloud
	p.loaded[1].appender = kumpe
	var lookups int
	p.lookup = func(context.Context, string) ([]string, error) {
		lookups++
		if lookups == 1 {
			return []string{"pns31.kumpedns.us", "pns32.kumpedns.us"}, nil
		}
		return []string{"ns11.kumpedns.us", "ns12.kumpedns.us"}, nil
	}

	if _, err := p.AppendRecords(context.Background(), "example.com.", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AppendRecords(context.Background(), "example.com.", nil); err != nil {
		t.Fatal(err)
	}
	if cloud.appends != 1 || kumpe.appends != 1 {
		t.Fatalf("appends cloud=%d kumpe=%d", cloud.appends, kumpe.appends)
	}
}

func TestOlderLookupDoesNotReplaceNewerProvider(t *testing.T) {
	p := testProvider()
	cloud := &fakeDNS{}
	kumpe := &fakeDNS{}
	p.loaded[0].appender = cloud
	p.loaded[1].appender = kumpe

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	var calls int
	p.lookup = func(context.Context, string) ([]string, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
			return []string{"pns31.kumpedns.us"}, nil
		}
		return []string{"ns11.kumpedns.us"}, nil
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := p.AppendRecords(context.Background(), "example.com.", nil)
		errCh <- err
	}()
	<-firstStarted
	if _, err := p.AppendRecords(context.Background(), "example.com.", nil); err != nil {
		t.Fatal(err)
	}
	close(releaseFirst)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if cloud.appends != 0 || kumpe.appends != 2 {
		t.Fatalf("appends cloud=%d kumpe=%d", cloud.appends, kumpe.appends)
	}
}

func TestZoneWalkUsesParentNameservers(t *testing.T) {
	p := testProvider()
	p.lookup = func(ctx context.Context, name string) ([]string, error) {
		switch name {
		case "www.example.com":
			return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
		case "example.com":
			return []string{"ns11.kumpedns.us", "ns12.kumpedns.us"}, nil
		default:
			t.Errorf("unexpected lookup %s", name)
			return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
		}
	}
	cloud := &fakeDNS{}
	kumpe := &fakeDNS{}
	p.loaded[0].appender = cloud
	p.loaded[1].appender = kumpe

	if _, err := p.AppendRecords(context.Background(), "www.example.com.", nil); err != nil {
		t.Fatal(err)
	}
	if cloud.appends != 0 || kumpe.appends != 1 {
		t.Fatalf("appends cloud=%d kumpe=%d", cloud.appends, kumpe.appends)
	}
}

func TestCaddyfileRoundTrip(t *testing.T) {
	input := `
autons {
	resolver 1.1.1.1
	resolver 8.8.8.8
	template pns*.kumpedns.us cloudns {
		auth_id id-1
		auth_password secret
	}
	template ns*.kumpedns.us powerdns {
		server_url https://www.kumpedns.us
		server_id localhost
		api_token token-1
	}
}
`
	var parsed Provider
	if err := parsed.UnmarshalCaddyfile(caddyfile.NewTestDispenser(input)); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	var restored Provider
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	defer cancel()
	if err := restored.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	if len(restored.loaded) != 2 {
		t.Fatalf("loaded %d providers", len(restored.loaded))
	}
	if strings.Join(restored.Resolvers, ",") != "1.1.1.1:53,8.8.8.8:53" {
		t.Fatalf("resolvers = %#v", restored.Resolvers)
	}
	cloud, ok := restored.loaded[0].appender.(*cloudns.Provider)
	if !ok {
		t.Fatalf("first provider is %T", restored.loaded[0].appender)
	}
	if cloud.AuthId != "id-1" || cloud.AuthPassword != "secret" {
		t.Fatalf("cloudns credentials = %#v", cloud.Provider)
	}
	pdns, ok := restored.loaded[1].appender.(*powerdns.Provider)
	if !ok {
		t.Fatalf("second provider is %T", restored.loaded[1].appender)
	}
	if pdns.ServerURL != "https://www.kumpedns.us" || pdns.ServerID != "localhost" || pdns.APIToken != "token-1" {
		t.Fatalf("powerdns config = %#v", pdns.Provider)
	}
}

func testProvider() *Provider {
	return &Provider{
		lookup: func(context.Context, string) ([]string, error) {
			return nil, nil
		},
		cache: map[string]cacheEntry{},
		loaded: []delegate{
			{pattern: "pns*.kumpedns.us", name: "cloudns", appender: &fakeDNS{}, deleter: &fakeDNS{}, getter: &fakeDNS{}, setter: &fakeDNS{}},
			{pattern: "ns*.kumpedns.us", name: "powerdns", appender: &fakeDNS{}, deleter: &fakeDNS{}, getter: &fakeDNS{}, setter: &fakeDNS{}},
		},
	}
}

type fakeDNS struct {
	appends int
}

func (f *fakeDNS) AppendRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	f.appends++
	return recs, nil
}

func (f *fakeDNS) DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	return recs, nil
}

func (f *fakeDNS) GetRecords(ctx context.Context, zone string) ([]libdns.Record, error) {
	return nil, nil
}

func (f *fakeDNS) SetRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	return recs, nil
}

func TestResolverSkipsNegativeAnswer(t *testing.T) {
	notFound := &net.DNSError{Err: "no such host", Name: "example.com", IsNotFound: true}
	hosts, err := resolveNames(context.Background(), "example.com", []string{"1.1.1.1:53", "8.8.8.8:53"}, func(ctx context.Context, server, name string) ([]string, error) {
		if server == "1.1.1.1:53" {
			return nil, notFound
		}
		return []string{"ns11.kumpedns.us"}, nil
	}, func(context.Context, string) ([]string, error) {
		t.Fatal("system resolver should not run after a positive answer")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0] != "ns11.kumpedns.us" {
		t.Fatalf("hosts = %#v", hosts)
	}
}

func TestResolverSkipsEmptyAnswer(t *testing.T) {
	hosts, err := resolveNames(context.Background(), "example.com", []string{"1.1.1.1:53", "8.8.8.8:53"}, func(ctx context.Context, server, name string) ([]string, error) {
		if server == "1.1.1.1:53" {
			return nil, nil
		}
		return []string{"pns31.kumpedns.us"}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0] != "pns31.kumpedns.us" {
		t.Fatalf("hosts = %#v", hosts)
	}
}

func TestResolverFallsBackToSystem(t *testing.T) {
	hosts, err := resolveNames(context.Background(), "example.com", []string{"1.1.1.1:53", "8.8.8.8:53"}, func(context.Context, string, string) ([]string, error) {
		return nil, errors.New("network unreachable")
	}, func(context.Context, string) ([]string, error) {
		return []string{"NS11.Kumpedns.US."}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0] != "ns11.kumpedns.us" {
		t.Fatalf("hosts = %#v", hosts)
	}
}

func TestResolversMergeDuringNameserverMove(t *testing.T) {
	hosts, err := resolveNames(context.Background(), "example.com", []string{"1.1.1.1:53", "8.8.8.8:53"}, func(ctx context.Context, server, name string) ([]string, error) {
		if server == "1.1.1.1:53" {
			return []string{"pns31.kumpedns.us"}, nil
		}
		return []string{"ns11.kumpedns.us", "pns31.kumpedns.us"}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 || hosts[0] != "pns31.kumpedns.us" || hosts[1] != "ns11.kumpedns.us" {
		t.Fatalf("hosts = %#v", hosts)
	}
	got, _, err := testProvider().selectDelegate(hosts)
	if err != nil {
		t.Fatal(err)
	}
	if got.name != "cloudns" {
		t.Fatalf("selected %s, want cloudns", got.name)
	}
}

func TestDialUsesRequestedNetwork(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conn, err := dialDNS(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}
