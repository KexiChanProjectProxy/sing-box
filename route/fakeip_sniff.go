package route

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/contrab/freelru"
	"github.com/sagernet/sing/contrab/maphash"

	mDNS "github.com/miekg/dns"
)

const (
	// fakeIPSniffFailureTTL is how long a failed reverse lookup is remembered.
	fakeIPSniffFailureTTL = time.Second
	// fakeIPSniffCacheSize bounds each of the result and failure caches.
	fakeIPSniffCacheSize = 8192
)

var errFakeIPSniffRecentFailure = E.New("recent lookup failed")

type fakeIPSniffExchanger interface {
	Exchange(ctx context.Context, message *mDNS.Msg, options adapter.DNSQueryOptions) (*mDNS.Msg, error)
}

type fakeIPSniffCacheKey struct {
	server  string
	address netip.Addr
}

type fakeIPSniffCall struct {
	done   chan struct{}
	domain string
	err    error
}

// fakeIPSniffer caches reverse lookups for fakeip-sniff by itself instead of
// through the DNS client: a mapping must live exactly as long as the PTR
// record's TTL, regardless of the global min_ttl, optimistic, disable_expire
// or store_dns settings, and a failure exactly fakeIPSniffFailureTTL,
// regardless of the SOA negative TTL.
// Concurrent lookups of one address share a single query.
type fakeIPSniffer struct {
	results  *freelru.Cache[fakeIPSniffCacheKey, string]
	failures *freelru.Cache[fakeIPSniffCacheKey, struct{}]
	access   sync.Mutex
	inflight map[fakeIPSniffCacheKey]*fakeIPSniffCall
}

func newFakeIPSniffer() *fakeIPSniffer {
	results := common.Must1(freelru.New[fakeIPSniffCacheKey, string](fakeIPSniffCacheSize, maphash.NewHasher[fakeIPSniffCacheKey]().Hash32, true))
	failures := common.Must1(freelru.New[fakeIPSniffCacheKey, struct{}](fakeIPSniffCacheSize, maphash.NewHasher[fakeIPSniffCacheKey]().Hash32, true))
	failures.SetLifetime(fakeIPSniffFailureTTL)
	return &fakeIPSniffer{
		results:  results,
		failures: failures,
		inflight: make(map[fakeIPSniffCacheKey]*fakeIPSniffCall),
	}
}

func (s *fakeIPSniffer) Purge() {
	s.results.Purge()
	s.failures.Purge()
}

// lookup returns the cached domain for key, or joins (or starts) the query
// for it. The query runs detached from ctx, bounded only by its own timeout,
// so a caller that gives up does not turn the result into a failure for the
// others; such a caller gets ctx.Err() and nothing is cached on its behalf.
func (s *fakeIPSniffer) lookup(ctx context.Context, key fakeIPSniffCacheKey, query func(ctx context.Context) (string, uint32, error)) (string, error) {
	if domain, cached := s.results.Get(key); cached {
		return domain, nil
	}
	if _, failed := s.failures.Get(key); failed {
		return "", errFakeIPSniffRecentFailure
	}
	s.access.Lock()
	call, running := s.inflight[key]
	if !running {
		call = &fakeIPSniffCall{done: make(chan struct{})}
		s.inflight[key] = call
	}
	s.access.Unlock()
	if !running {
		go s.run(context.WithoutCancel(ctx), key, call, query)
	}
	select {
	case <-call.done:
		return call.domain, call.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *fakeIPSniffer) run(ctx context.Context, key fakeIPSniffCacheKey, call *fakeIPSniffCall, query func(ctx context.Context) (string, uint32, error)) {
	domain, ttl, err := query(ctx)
	if err != nil {
		s.failures.Add(key, struct{}{})
	} else {
		s.failures.Remove(key)
		if ttl > 0 {
			s.results.AddWithLifetime(key, domain, time.Duration(ttl)*time.Second)
		}
	}
	call.domain, call.err = domain, err
	s.access.Lock()
	delete(s.inflight, key)
	s.access.Unlock()
	close(call.done)
}

// actionFakeIPSniff asks an external fakeip DNS server for the domain behind
// the destination address with a PTR query, and on success routes the
// connection by that domain as if a local fakeip store had answered.
// Every failure is logged and leaves the connection untouched (fail open).
func (r *Router) actionFakeIPSniff(ctx context.Context, metadata *adapter.InboundContext, action *R.RuleActionFakeIPSniff) {
	if !metadata.Destination.IsIP() || metadata.FakeIPSniffed {
		return
	}
	address := metadata.Destination.Addr.Unmap()
	key := fakeIPSniffCacheKey{server: action.Server, address: address}
	domain, err := r.fakeIPSniffer.lookup(ctx, key, func(queryCtx context.Context) (string, uint32, error) {
		return lookupFakeIPDomain(queryCtx, r.dns, r.dnsTransport, action, address)
	})
	if err != nil {
		switch {
		case errors.Is(err, errFakeIPSniffRecentFailure):
			r.logger.DebugEventContext(ctx, "route.fakeip_sniff.skipped", "fakeip sniff skipped due to recent failure", log.String("address", address.String()))
		case ctx.Err() != nil:
			r.logger.DebugEventContext(ctx, "route.fakeip_sniff.canceled", "fakeip sniff canceled", log.String("address", address.String()), log.Err(err))
		default:
			r.logger.WarnEventContext(ctx, "route.fakeip_sniff.failed", "fakeip sniff failed, keep destination address", log.String("address", address.String()), log.String("server", action.Server), log.Err(err))
		}
		return
	}
	// Like a local fakeip hit, map UDP replies back to the address the
	// client sent to, even if a route-options action has overridden it since.
	if metadata.RouteOriginalDestination.IsValid() {
		metadata.OriginDestination = metadata.RouteOriginalDestination
	} else {
		metadata.OriginDestination = metadata.Destination
	}
	metadata.Destination = M.Socksaddr{
		Fqdn: domain,
		Port: metadata.Destination.Port,
	}
	metadata.Domain = domain
	metadata.IPVersion = 0
	metadata.FakeIP = true
	metadata.FakeIPSniffed = true
	r.logger.DebugEventContext(ctx, "route.fakeip_sniff.result", "found fakeip domain", log.String("address", address.String()), log.String("domain", domain))
}

// lookupFakeIPDomain returns the first PTR target for address and its TTL.
// It bypasses the DNS client cache; fakeIPSniffer caches the result.
func lookupFakeIPDomain(ctx context.Context, exchanger fakeIPSniffExchanger, transports overrideIPTransportFinder, action *R.RuleActionFakeIPSniff, address netip.Addr) (string, uint32, error) {
	transport, loaded := transports.Transport(action.Server)
	if !loaded {
		return "", 0, E.New("DNS server not found: ", action.Server)
	}
	name, err := mDNS.ReverseAddr(address.Unmap().String())
	if err != nil {
		return "", 0, err
	}
	message := &mDNS.Msg{
		MsgHdr: mDNS.MsgHdr{
			Id:               mDNS.Id(),
			RecursionDesired: true,
		},
		Question: []mDNS.Question{{
			Name:   name,
			Qtype:  mDNS.TypePTR,
			Qclass: mDNS.ClassINET,
		}},
	}
	response, err := exchanger.Exchange(ctx, message, adapter.DNSQueryOptions{
		Transport:              transport,
		Timeout:                action.Timeout,
		DisableCache:           true,
		DisableOptimisticCache: true,
	})
	if err != nil {
		return "", 0, err
	}
	if response.Rcode != mDNS.RcodeSuccess {
		return "", 0, E.New("PTR query returned ", mDNS.RcodeToString[response.Rcode])
	}
	for _, answer := range response.Answer {
		record, isPTR := answer.(*mDNS.PTR)
		if !isPTR {
			continue
		}
		domain := strings.TrimSuffix(record.Ptr, ".")
		if M.IsDomainName(domain) {
			return domain, record.Hdr.Ttl, nil
		}
	}
	return "", 0, E.New("no PTR record in response")
}

// validateFakeIPSniffServers fails startup on a fakeip-sniff action whose
// server does not exist, which would otherwise fail open on every connection.
func (r *Router) validateFakeIPSniffServers() error {
	for i, rule := range r.rules {
		action, isFakeIPSniff := rule.Action().(*R.RuleActionFakeIPSniff)
		if !isFakeIPSniff {
			continue
		}
		if _, loaded := r.dnsTransport.Transport(action.Server); !loaded {
			return E.New("rule[", i, "]: fakeip-sniff: DNS server not found: ", action.Server)
		}
	}
	return nil
}
