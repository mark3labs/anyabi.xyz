package main

import (
	"log"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/pocketbase/pocketbase/core"
)

// Abuse protection: per-client rate limits and an IP ban list.
//
// Both identify a client by its IP address. In production every request comes
// through Cloudflare, so the connection's address is Cloudflare's and the
// visitor's address is in the CF-Connecting-IP header.

// clientIPHeader is the proxy header that carries the visitor's IP address.
// Requests without it (local development) are identified by their connection.
//
// A client that can reach the app without going through Cloudflare can set
// this header itself, so the origin should only accept Cloudflare's traffic.
// If the app is ever served without Cloudflare, change this to match.
const clientIPHeader = "CF-Connecting-IP"

// bannedIPsCollection lists the client IPs that are refused, one per record,
// in its "ip" field. Manage it from the PocketBase dashboard.
const bannedIPsCollection = "bannedIPs"

// rateLimitRules are the limits the app needs, enforced per client IP by
// PocketBase's rate limiter.
//
// They are defaults: on start, a rule that is missing from the app settings is
// added, and one that is already there is kept as configured. To change a
// limit on a running site, edit the rule in the PocketBase dashboard.
var rateLimitRules = []core.RateLimitRule{
	// ABI lookups from the web UI.
	{Label: "/get-abi", MaxRequests: 20, Duration: 10},
	// The JSON API, and PocketBase's own API.
	{Label: "/api/", MaxRequests: 300, Duration: 10},
}

// applyProtectionSettings makes sure PocketBase's rate limiter is on, has
// rateLimitRules, and reads the client IP from clientIPHeader first. Anything
// else in the settings, including other rules and proxy headers, is kept.
func applyProtectionSettings(app core.App) error {
	settings := app.Settings()
	changed := false

	if !settings.RateLimits.Enabled {
		settings.RateLimits.Enabled = true
		changed = true
	}

	for _, rule := range rateLimitRules {
		i := slices.IndexFunc(settings.RateLimits.Rules, func(r core.RateLimitRule) bool {
			return r.Label == rule.Label && r.Audience == rule.Audience
		})
		if i < 0 {
			settings.RateLimits.Rules = append(settings.RateLimits.Rules, rule)
			changed = true
		}
	}

	headers := settings.TrustedProxy.Headers
	if len(headers) == 0 || !strings.EqualFold(headers[0], clientIPHeader) {
		others := slices.DeleteFunc(slices.Clone(headers), func(h string) bool {
			return strings.EqualFold(h, clientIPHeader)
		})
		settings.TrustedProxy.Headers = append([]string{clientIPHeader}, others...)
		changed = true
	}

	if !changed {
		return nil
	}
	return app.Save(settings)
}

// banList is an in-memory copy of the banned IPs, so that checking a request
// doesn't cost a database query.
type banList struct {
	ips atomic.Pointer[map[netip.Addr]struct{}]
}

// watch keeps the list current when records are added, changed or removed.
func (b *banList) watch(app core.App) {
	reload := func(e *core.RecordEvent) error {
		if err := b.reload(e.App); err != nil {
			log.Println("Error reloading banned IPs:", err)
		}
		return e.Next()
	}
	app.OnRecordAfterCreateSuccess(bannedIPsCollection).BindFunc(reload)
	app.OnRecordAfterUpdateSuccess(bannedIPsCollection).BindFunc(reload)
	app.OnRecordAfterDeleteSuccess(bannedIPsCollection).BindFunc(reload)
}

// reload reads the list from the database.
func (b *banList) reload(app core.App) error {
	records, err := app.FindAllRecords(bannedIPsCollection)
	if err != nil {
		return err
	}
	ips := make([]string, len(records))
	for i, record := range records {
		ips[i] = record.GetString("ip")
	}
	b.set(ips)
	return nil
}

// set replaces the list. Entries that aren't IP addresses are skipped.
func (b *banList) set(ips []string) {
	banned := make(map[netip.Addr]struct{}, len(ips))
	for _, ip := range ips {
		addr, err := netip.ParseAddr(strings.TrimSpace(ip))
		if err != nil {
			log.Printf("Ignoring banned IP %q: not an IP address", ip)
			continue
		}
		banned[addr.Unmap()] = struct{}{}
	}
	b.ips.Store(&banned)
}

// has reports whether ip is banned, however the address is written
// (2001:db8::1 and 2001:0db8:0:0:0:0:0:1 are the same client).
func (b *banList) has(ip string) bool {
	banned := b.ips.Load()
	if banned == nil {
		return false
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	_, ok := (*banned)[addr.Unmap()]
	return ok
}

// block is a middleware that refuses requests from banned IPs.
func (b *banList) block(e *core.RequestEvent) error {
	if b.has(e.RealIP()) {
		return e.ForbiddenError("Your IP address has been blocked.", nil)
	}
	return e.Next()
}
