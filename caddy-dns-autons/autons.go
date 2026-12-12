// Package autons is a Caddy DNS provider that picks CloudNS or PowerDNS
// while Let's Encrypt is solving a DNS-01 challenge. Each challenge looks up
// the zone's current nameservers, so a certificate issued through CloudNS is
// renewed through Kumpedns after the zone's nameservers change.
package autons

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/libdns/libdns"
	"go.uber.org/zap"

	_ "github.com/caddy-dns/cloudns"
	_ "github.com/caddy-dns/powerdns"
)

var defaultResolvers = []string{"1.1.1.1:53", "8.8.8.8:53"}

func init() {
	caddy.RegisterModule(Provider{})
}

// Provider solves ACME DNS-01 challenges by delegating to the DNS provider
// whose nameserver template matches the zone's current nameservers.
type Provider struct {
	Resolvers []string        `json:"resolvers,omitempty"`
	Rules     []*templateRule `json:"rules,omitempty"`

	logger  *zap.Logger
	lookup  func(context.Context, string) ([]string, error)
	loaded  []delegate
	cache   map[string]cacheEntry
	nextGen map[string]uint64
	mu      sync.Mutex
}

type templateRule struct {
	Pattern  string          `json:"pattern"`
	Provider json.RawMessage `json:"provider" caddy:"namespace=dns.providers inline_key=name"`
}

type delegate struct {
	pattern  string
	name     string
	appender libdns.RecordAppender
	deleter  libdns.RecordDeleter
	getter   libdns.RecordGetter
	setter   libdns.RecordSetter
}

type cacheEntry struct {
	d   delegate
	gen uint64
}

type hostQuery func(context.Context, string, string) ([]string, error)
type systemQuery func(context.Context, string) ([]string, error)

// CaddyModule returns the Caddy module information.
func (Provider) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "dns.providers.autons",
		New: func() caddy.Module { return new(Provider) },
	}
}

// Provision loads each template's DNS provider.
func (p *Provider) Provision(ctx caddy.Context) error {
	p.logger = ctx.Logger(p)
	p.cache = make(map[string]cacheEntry)
	p.nextGen = make(map[string]uint64)
	p.loaded = p.loaded[:0]
	if err := p.prepareLookup(); err != nil {
		return err
	}

	if len(p.Rules) == 0 {
		return fmt.Errorf("at least one nameserver template is required")
	}

	for i, rule := range p.Rules {
		if rule == nil || strings.TrimSpace(rule.Pattern) == "" {
			return fmt.Errorf("template %d is missing a nameserver pattern", i+1)
		}
		pattern := strings.ToLower(strings.TrimSpace(rule.Pattern))
		if _, err := path.Match(pattern, "example"); err != nil {
			return fmt.Errorf("template %q: %w", rule.Pattern, err)
		}
		name, err := providerName(rule.Provider)
		if err != nil {
			return fmt.Errorf("template %q: %w", rule.Pattern, err)
		}
		mod, err := ctx.LoadModule(rule, "Provider")
		if err != nil {
			return fmt.Errorf("template %q: %w", rule.Pattern, err)
		}
		appender, ok1 := mod.(libdns.RecordAppender)
		deleter, ok2 := mod.(libdns.RecordDeleter)
		getter, ok3 := mod.(libdns.RecordGetter)
		setter, ok4 := mod.(libdns.RecordSetter)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return fmt.Errorf("DNS provider %s does not support certificate DNS updates", name)
		}
		p.loaded = append(p.loaded, delegate{
			pattern:  pattern,
			name:     name,
			appender: appender,
			deleter:  deleter,
			getter:   getter,
			setter:   setter,
		})
	}
	return nil
}

func (p *Provider) prepareLookup() error {
	resolvers := make([]string, 0, len(p.Resolvers))
	for _, resolver := range p.Resolvers {
		normalized, err := normalizeResolver(resolver)
		if err != nil {
			return err
		}
		resolvers = append(resolvers, normalized)
	}
	if len(resolvers) == 0 {
		resolvers = append([]string(nil), defaultResolvers...)
	}
	p.Resolvers = resolvers
	p.lookup = func(ctx context.Context, name string) ([]string, error) {
		return resolveNames(ctx, name, resolvers, queryServer, querySystem)
	}
	return nil
}

// UnmarshalCaddyfile sets up the provider from Caddyfile tokens. Syntax:
//
//	autons {
//	    resolver 1.1.1.1
//	    resolver 8.8.8.8
//	    template pns*.kumpedns.us cloudns {
//	        ...
//	    }
//	    template ns*.kumpedns.us powerdns {
//	        ...
//	    }
//	}
//
// A template is a shell pattern matched against the full nameserver host.
// "*" matches any text, so ns14.kumpedns.us matches ns*.kumpedns.us without
// another config change. The first matching template wins. Every authoritative
// nameserver must match that same template.
func (p *Provider) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		if d.NextArg() {
			return d.ArgErr()
		}
		for nesting := d.Nesting(); d.NextBlock(nesting); {
			switch d.Val() {
			case "resolver":
				if !d.NextArg() {
					return d.ArgErr()
				}
				resolver, err := normalizeResolver(d.Val())
				if err != nil {
					return d.WrapErr(err)
				}
				if d.NextArg() {
					return d.ArgErr()
				}
				p.Resolvers = append(p.Resolvers, resolver)
			case "template":
				if err := p.unmarshalTemplate(d); err != nil {
					return err
				}
			default:
				return d.Errf("unrecognized subdirective '%s'", d.Val())
			}
		}
	}
	if len(p.Rules) == 0 {
		return d.Err("at least one template is required")
	}
	return nil
}

func (p *Provider) unmarshalTemplate(d *caddyfile.Dispenser) error {
	if !d.NextArg() {
		return d.ArgErr()
	}
	pattern := d.Val()
	if _, err := path.Match(strings.ToLower(pattern), "example"); err != nil {
		return d.Errf("invalid nameserver template %q: %v", pattern, err)
	}
	if !d.NextArg() {
		return d.ArgErr()
	}
	provName := d.Val()
	if d.NextArg() {
		return d.ArgErr()
	}

	modInfo, err := caddy.GetModule("dns.providers." + provName)
	if err != nil {
		return d.Errf("unknown DNS provider '%s'", provName)
	}
	inst := modInfo.New()
	unmarshaller, ok := inst.(caddyfile.Unmarshaler)
	if !ok {
		return d.Errf("DNS provider '%s' cannot be configured from a Caddyfile", provName)
	}
	if err := unmarshaller.UnmarshalCaddyfile(d.NewFromNextSegment()); err != nil {
		return err
	}
	raw := caddyconfig.JSONModuleObject(inst, "name", provName, nil)
	if len(raw) == 0 {
		return d.Errf("could not encode DNS provider '%s'", provName)
	}
	p.Rules = append(p.Rules, &templateRule{
		Pattern:  pattern,
		Provider: raw,
	})
	return nil
}

// AppendRecords creates the ACME TXT record with the provider that owns the zone.
func (p *Provider) AppendRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	d, err := p.delegateFor(ctx, zone)
	if err != nil {
		return nil, err
	}
	return d.appender.AppendRecords(ctx, zone, recs)
}

// DeleteRecords removes the ACME TXT record with the provider selected for the zone now.
func (p *Provider) DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	d, err := p.delegateFor(ctx, zone)
	if err != nil {
		return nil, err
	}
	return d.deleter.DeleteRecords(ctx, zone, recs)
}

// GetRecords lists records using the provider selected for the zone.
func (p *Provider) GetRecords(ctx context.Context, zone string) ([]libdns.Record, error) {
	d, err := p.delegateFor(ctx, zone)
	if err != nil {
		return nil, err
	}
	return d.getter.GetRecords(ctx, zone)
}

// SetRecords updates records using the provider selected for the zone.
func (p *Provider) SetRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	d, err := p.delegateFor(ctx, zone)
	if err != nil {
		return nil, err
	}
	return d.setter.SetRecords(ctx, zone, recs)
}

func (p *Provider) delegateFor(ctx context.Context, zone string) (delegate, error) {
	if p.lookup == nil || len(p.loaded) == 0 {
		return delegate{}, fmt.Errorf("nameserver DNS provider is not provisioned")
	}
	key := normalize(zone)

	p.mu.Lock()
	if p.nextGen == nil {
		p.nextGen = make(map[string]uint64)
	}
	p.nextGen[key]++
	myGen := p.nextGen[key]
	p.mu.Unlock()

	hosts, err := p.lookupZone(ctx, key)
	if err != nil {
		return delegate{}, err
	}
	selected, matched, err := p.selectDelegate(hosts)
	if err != nil {
		return delegate{}, fmt.Errorf("zone %s: %w", key, err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cache == nil {
		p.cache = make(map[string]cacheEntry)
	}
	if prev, ok := p.cache[key]; ok && prev.gen > myGen {
		selected = prev.d
		matched = nil
	} else {
		p.cache[key] = cacheEntry{d: selected, gen: myGen}
	}
	if p.logger != nil {
		p.logger.Info("selected DNS provider for certificate challenge",
			zap.String("zone", key),
			zap.String("provider", selected.name),
			zap.String("template", selected.pattern),
			zap.Strings("nameservers", matched),
		)
	}
	return selected, nil
}

func (p *Provider) lookupZone(ctx context.Context, zone string) ([]string, error) {
	var lastNotFound error
	for _, name := range zoneCandidates(zone) {
		hosts, err := p.lookup(ctx, name)
		if err != nil {
			if isNotFound(err) {
				lastNotFound = err
				continue
			}
			return nil, fmt.Errorf("lookup nameservers for %s: %w", name, err)
		}
		if len(hosts) == 0 {
			continue
		}
		return hosts, nil
	}
	if lastNotFound != nil {
		return nil, fmt.Errorf("no nameservers found for %s: %w", zone, lastNotFound)
	}
	return nil, fmt.Errorf("no nameservers found for %s", zone)
}

func (p *Provider) selectDelegate(hosts []string) (delegate, []string, error) {
	matchedByRule := map[int][]string{}
	var order []int
	var unmatched []string
	for _, host := range hosts {
		host = normalize(host)
		if host == "" {
			continue
		}
		rule := -1
		for i, candidate := range p.loaded {
			ok, err := path.Match(candidate.pattern, host)
			if err != nil {
				return delegate{}, nil, fmt.Errorf("template %q: %w", candidate.pattern, err)
			}
			if ok {
				rule = i
				break
			}
		}
		if rule == -1 {
			unmatched = append(unmatched, host)
			continue
		}
		if _, seen := matchedByRule[rule]; !seen {
			order = append(order, rule)
		}
		matchedByRule[rule] = append(matchedByRule[rule], host)
	}
	if len(unmatched) > 0 {
		return delegate{}, nil, fmt.Errorf("authoritative nameservers not covered by a template: %s (nameservers: %s; templates: %s)", strings.Join(unmatched, ", "), strings.Join(normalizedHosts(hosts), ", "), p.templateList())
	}
	if len(order) == 0 {
		return delegate{}, nil, fmt.Errorf("no nameserver matched a template (nameservers: %s; templates: %s)", strings.Join(normalizedHosts(hosts), ", "), p.templateList())
	}
	if len(order) > 1 {
		parts := make([]string, 0, len(order))
		for _, idx := range order {
			d := p.loaded[idx]
			parts = append(parts, fmt.Sprintf("%s matches %s (%s)", strings.Join(matchedByRule[idx], ", "), d.pattern, d.name))
		}
		return delegate{}, nil, fmt.Errorf("nameservers match more than one template: %s", strings.Join(parts, "; "))
	}
	return p.loaded[order[0]], matchedByRule[order[0]], nil
}

func (p *Provider) templateList() string {
	patterns := make([]string, len(p.loaded))
	for i, d := range p.loaded {
		patterns[i] = d.pattern
	}
	return strings.Join(patterns, ", ")
}

func providerName(raw json.RawMessage) (string, error) {
	var meta struct {
		Name string `json:"name"`
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("missing DNS provider")
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", err
	}
	if meta.Name == "" {
		return "", fmt.Errorf("missing DNS provider name")
	}
	return meta.Name, nil
}

func zoneCandidates(zone string) []string {
	name := normalize(zone)
	var out []string
	for strings.Contains(name, ".") {
		out = append(out, name)
		_, rest, _ := strings.Cut(name, ".")
		name = rest
	}
	return out
}

func normalize(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

func normalizeResolver(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("missing resolver address")
	}
	if host, port, err := net.SplitHostPort(raw); err == nil {
		if host == "" || port == "" {
			return "", fmt.Errorf("invalid resolver %q", raw)
		}
		return net.JoinHostPort(host, port), nil
	}
	return net.JoinHostPort(raw, "53"), nil
}

func normalizedHosts(hosts []string) []string {
	out := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if host = normalize(host); host != "" {
			out = append(out, host)
		}
	}
	return out
}

func isNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func resolveNames(ctx context.Context, name string, servers []string, query hostQuery, system systemQuery) ([]string, error) {
	if len(servers) == 0 {
		servers = defaultResolvers
	}
	var (
		found       []string
		foundServer string
		notFound    int
		failures    []string
	)
	for _, server := range servers {
		hosts, err := query(ctx, server, name)
		switch {
		case err == nil && len(hosts) > 0:
			hosts = normalizedHosts(hosts)
			if found != nil && !sameHosts(found, hosts) {
				return nil, fmt.Errorf("resolvers disagree for %s: %s returned %s; %s returned %s", name, foundServer, strings.Join(found, ", "), server, strings.Join(hosts, ", "))
			}
			found = hosts
			foundServer = server
		case err == nil || isNotFound(err):
			notFound++
		default:
			failures = append(failures, fmt.Sprintf("%s: %v", server, err))
		}
	}
	if found != nil {
		return found, nil
	}
	if notFound > 0 && len(failures) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	publicErr := fmt.Errorf("public resolvers unreachable for %s: %s", name, strings.Join(failures, "; "))
	if system == nil {
		if notFound > 0 {
			return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
		}
		return nil, publicErr
	}
	hosts, err := system(ctx, name)
	if err == nil && len(hosts) > 0 {
		return normalizedHosts(hosts), nil
	}
	if isNotFound(err) || (err == nil && len(hosts) == 0) {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return nil, fmt.Errorf("%w; system resolver: %v", publicErr, err)
}

func sameHosts(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, host := range a {
		seen[normalize(host)]++
	}
	for _, host := range b {
		host = normalize(host)
		if seen[host] == 0 {
			return false
		}
		seen[host]--
	}
	return true
}

func queryServer(ctx context.Context, server, name string) ([]string, error) {
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialDNS(ctx, network, server)
		},
	}
	return lookupNS(ctx, resolver, name)
}

func querySystem(ctx context.Context, name string) ([]string, error) {
	return lookupNS(ctx, net.DefaultResolver, name)
}

func lookupNS(ctx context.Context, resolver *net.Resolver, name string) ([]string, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	records, err := resolver.LookupNS(lookupCtx, name)
	if err != nil {
		return nil, err
	}
	hosts := make([]string, 0, len(records))
	for _, record := range records {
		if host := normalize(record.Host); host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts, nil
}

func dialDNS(ctx context.Context, network, server string) (net.Conn, error) {
	if network == "" {
		network = "udp"
	}
	var dialer net.Dialer
	dialer.Timeout = 5 * time.Second
	return dialer.DialContext(ctx, network, server)
}

// Interface guards.
var (
	_ caddy.Provisioner     = (*Provider)(nil)
	_ caddyfile.Unmarshaler = (*Provider)(nil)
	_ libdns.RecordGetter   = (*Provider)(nil)
	_ libdns.RecordAppender = (*Provider)(nil)
	_ libdns.RecordSetter   = (*Provider)(nil)
	_ libdns.RecordDeleter  = (*Provider)(nil)
)
