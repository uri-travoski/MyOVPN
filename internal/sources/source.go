package sources

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/uri-travoski/MyOVPN/internal/core"
)

// Source is a pluggable provider of normalized OpenVPN servers.
type Source interface {
	ID() string
	Name() string
	Tag() string
	Fetch(ctx context.Context, client *http.Client) ([]core.Server, error)
}

// FetchResult summarizes the merged server list and which sources succeeded.
type FetchResult struct {
	Servers    []core.Server
	SourceUsed string
	UsingCache bool
	CacheAge   time.Duration
	Errors     map[string]error
}

// FetchAll fetches servers according to sourceOrder and enabled flags, caching to cachePath.
// Independent sources are fetched concurrently to minimize cold-start latency.
// VPN Gate mirrors are skipped unless the primary VPN Gate source fails.
func FetchAll(
	ctx context.Context,
	client *http.Client,
	sourceOrder []string,
	enabled map[string]bool,
	customURLs []string,
	importDir string,
	cachePath string,
	forceRefresh bool,
) FetchResult {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	now := time.Now()

	if !forceRefresh && cachePath != "" {
		if cached, fresh, err := core.LoadServerCache(cachePath, now); err == nil && fresh && len(cached.Servers) > 0 {
			return FetchResult{
				Servers:    cached.Servers,
				SourceUsed: cached.Source,
				UsingCache: false,
				CacheAge:   now.Sub(cached.FetchedAt),
			}
		}
	}

	registry := map[string]Source{
		"vpngate":         NewVPNGateSource(),
		"vpngate_mirrors": NewVPNGateMirrorsSource(),
		"vpnbook":         NewVPNBookSource(),
		"freeopenvpn":     NewFreeOpenVPNSource(),
		"vpnobratno":      NewVPNObratnoSource(),
		"imported":        NewImportedSource(importDir),
		"custom_url":      NewCustomURLsSource(customURLs),
	}

	type fetchOutcome struct {
		id      string
		name    string
		servers []core.Server
		err     error
	}

	// Build ordered primary sources (excluding cache and conditional vpngate_mirrors).
	var primaryIDs []string
	mirrorsEnabled := false
	for _, id := range sourceOrder {
		if id == "cache" {
			continue
		}
		if on, exists := enabled[id]; exists && !on {
			continue
		}
		if id == "vpngate_mirrors" {
			mirrorsEnabled = true
			continue
		}
		if _, ok := registry[id]; ok {
			primaryIDs = append(primaryIDs, id)
		}
	}

	outcomes := make([]fetchOutcome, len(primaryIDs))
	fetchCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var wgDone = make(chan struct{})
	go func() {
		defer close(wgDone)
		type slotRes struct {
			idx int
			res fetchOutcome
		}
		ch := make(chan slotRes, len(primaryIDs))
		for i, id := range primaryIDs {
			i, id := i, id
			src := registry[id]
			go func() {
				srvs, err := src.Fetch(fetchCtx, client)
				ch <- slotRes{
					idx: i,
					res: fetchOutcome{id: id, name: src.Name(), servers: srvs, err: err},
				}
			}()
		}
		for range primaryIDs {
			r := <-ch
			outcomes[r.idx] = r.res
		}
	}()
	<-wgDone

	var merged []core.Server
	var usedNames []string
	errs := make(map[string]error)
	vpngateOK := false

	for _, o := range outcomes {
		if o.err != nil {
			errs[o.id] = o.err
			continue
		}
		if len(o.servers) > 0 {
			if o.id == "vpngate" {
				vpngateOK = true
			}
			merged = append(merged, o.servers...)
			usedNames = append(usedNames, o.name)
		}
	}

	// PRD: Use VPN Gate mirrors only when primary #1 is unreachable/empty.
	if mirrorsEnabled && !vpngateOK {
		if src, ok := registry["vpngate_mirrors"]; ok {
			mirrorCtx, mirrorCancel := context.WithTimeout(ctx, 10*time.Second)
			srvs, err := src.Fetch(mirrorCtx, client)
			mirrorCancel()
			if err != nil {
				errs["vpngate_mirrors"] = err
			} else if len(srvs) > 0 {
				merged = append(merged, srvs...)
				usedNames = append(usedNames, src.Name())
			}
		}
	}

	merged = core.DedupeServers(merged)

	if len(merged) > 0 {
		sourceLabel := "Online"
		if len(usedNames) > 0 {
			sourceLabel = usedNames[0]
			if len(usedNames) > 1 {
				sourceLabel = fmt.Sprintf("%s (+%d)", usedNames[0], len(usedNames)-1)
			}
		}
		if cachePath != "" {
			_ = core.SaveServerCache(cachePath, core.CachedServerList{
				FetchedAt: now,
				Source:    sourceLabel,
				Servers:   merged,
			})
		}
		return FetchResult{
			Servers:    merged,
			SourceUsed: sourceLabel,
			UsingCache: false,
			Errors:     errs,
		}
	}

	// Fallback to local cache when every online source fails (FR-1)
	if cachePath != "" && enabled["cache"] {
		if cached, _, err := core.LoadServerCache(cachePath, now); err == nil && len(cached.Servers) > 0 {
			return FetchResult{
				Servers:    cached.Servers,
				SourceUsed: "Cache (" + cached.Source + ")",
				UsingCache: true,
				CacheAge:   now.Sub(cached.FetchedAt),
				Errors:     errs,
			}
		}
	}

	return FetchResult{
		Errors: errs,
	}
}
