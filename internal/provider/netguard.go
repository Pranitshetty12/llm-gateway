package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Guard is the SSRF policy. Allow lists host names that may be private and use
// plain HTTP (the bundled mocks). It comes from the operator's environment,
// never from the database or a request.
type Guard struct{ Allow map[string]bool }

// CheckURL validates a provider base URL before it is stored or used.
func (g Guard) CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return errors.New("invalid URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("URL must not contain credentials, query or fragment")
	}
	host := strings.ToLower(u.Hostname())
	if g.Allow[host] && (u.Scheme == "http" || u.Scheme == "https") {
		return nil
	}
	if u.Scheme != "https" {
		return errors.New("URL must use https")
	}
	if p := u.Port(); p != "" && p != "443" {
		return errors.New("URL must use port 443")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !public(ip) {
		return errors.New("URL must not point at a private address")
	}
	return nil
}

var blocked = func() (out []netip.Prefix) {
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Client returns an HTTP client that resolves first, checks every address and
// dials the checked address, so DNS rebinding cannot bypass the policy. It has
// no proxy, no redirects and no HTTP/2, whose transparent retries would be
// harder to account for.
func (g Guard) Client(maxConns int) *http.Client {
	d := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	tr := &http.Transport{
		Protocols:              &protocols,
		MaxIdleConnsPerHost:    maxConns,
		MaxConnsPerHost:        maxConns,
		IdleConnTimeout:        60 * time.Second,
		TLSHandshakeTimeout:    5 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if g.Allow[strings.ToLower(host)] {
				return d.DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !public(ip) {
					return nil, fmt.Errorf("blocked address for provider host")
				}
			}
			for _, ip := range ips {
				var c net.Conn
				if c, err = d.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port)); err == nil {
					return c, nil
				}
			}
			if err == nil {
				err = errors.New("no addresses")
			}
			return nil, err
		},
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
