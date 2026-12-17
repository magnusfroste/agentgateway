package main

import (
	"context"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Who is calling, without a key per guest. On a Docker network the embedded
// DNS answers reverse lookups with the container's name, and the hotel names
// a guest's container agenthotel-<runtime>-<guest>-<id>. So the source
// address of a request is enough to log it under the guest's name.
var guestRe = regexp.MustCompile(`^agenthotel-(?:docker-app|git-app|git-compose|[a-z0-9]+)-(.+)-\d{10,}$`)

// guestName turns a reverse-DNS answer into the guest's name, or returns the
// container name as it is when it is not a guest's.
func guestName(ptr string) string {
	host := strings.TrimSuffix(ptr, ".")
	if i := strings.IndexByte(host, '.'); i > 0 {
		host = host[:i] // drop the network part: <container>.<network>
	}
	if m := guestRe.FindStringSubmatch(host); m != nil {
		return m[1]
	}
	return host
}

type callerCache struct {
	mu     sync.Mutex
	byIP   map[string]cachedName
	lookup func(ctx context.Context, ip string) ([]string, error)
	ttl    time.Duration
}

type cachedName struct {
	name string
	at   time.Time
}

func newCallerCache() *callerCache {
	return &callerCache{byIP: map[string]cachedName{}, lookup: net.DefaultResolver.LookupAddr, ttl: 10 * time.Minute}
}

// name returns the guest behind a remote address ("ip:port"). A failed
// lookup gives the IP, and is cached as briefly as a found one.
func (c *callerCache) name(remote string) string {
	ip := remote
	if h, _, err := net.SplitHostPort(remote); err == nil {
		ip = h
	}
	c.mu.Lock()
	if e, ok := c.byIP[ip]; ok && time.Since(e.at) < c.ttl {
		c.mu.Unlock()
		return e.name
	}
	c.mu.Unlock()

	name := ip
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	names, err := c.lookup(ctx, ip)
	cancel()
	if err == nil && len(names) > 0 {
		name = guestName(names[0])
	}
	c.mu.Lock()
	if len(c.byIP) > 4096 {
		c.byIP = map[string]cachedName{}
	}
	c.byIP[ip] = cachedName{name: name, at: time.Now()}
	c.mu.Unlock()
	return name
}
