package adapter

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	errUnsafeURL       = errors.New("unsafe download URL")
	errDownloadAddress = errors.New("invalid download address")
	errDownloadDNS     = errors.New("download DNS lookup failed")
	errNonPublic       = errors.New("non-public download address")
	errDownloadConnect = errors.New("download connection failed")
	errRedirects       = errors.New("too many download redirects")
)

type downloadHosts []string

func (hosts downloadHosts) validate(raw string) error {
	u, e := url.Parse(raw)
	if e != nil {
		return errUnsafeURL
	}
	host := strings.ToLower(u.Hostname())
	allowed := false
	for _, domain := range hosts {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			allowed = true
		}
	}
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") || !allowed || u.Fragment != "" {
		return errUnsafeURL
	}
	return nil
}
func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, s := range []string{"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "64:ff9b::/96"} {
		if netip.MustParsePrefix(s).Contains(ip) {
			return false
		}
	}
	return true
}

type idleConn struct{ net.Conn }

func (c idleConn) Read(b []byte) (int, error) {
	if e := c.SetReadDeadline(time.Now().Add(30 * time.Second)); e != nil {
		return 0, e
	}
	return c.Conn.Read(b)
}
func (hosts downloadHosts) client() *http.Client {
	tr := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 60 * time.Second, DisableCompression: true}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, e := net.SplitHostPort(address)
		if e != nil {
			return nil, errDownloadAddress
		}
		if e = hosts.validate("https://" + host + ":" + port); e != nil {
			return nil, e
		}
		ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if e != nil || len(ips) == 0 {
			return nil, errDownloadDNS
		}
		for _, ip := range ips {
			if !publicAddress(ip) {
				return nil, errNonPublic
			}
		}
		for _, ip := range ips {
			c, e := (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if e == nil {
				return idleConn{c}, nil
			}
		}
		return nil, errDownloadConnect
	}
	return &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errRedirects
		}
		return hosts.validate(req.URL.String())
	}}
}
