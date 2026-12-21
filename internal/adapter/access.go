package adapter

import (
	"crypto/subtle"
	"net"
	"net/http"
	"sync"
	"time"
)

type access uint8

const (
	anonymous access = iota
	searchAccess
	downloadAccess
	adminAccess
)

func (c Config) authenticate(key string) access {
	if key == "" {
		return anonymous
	}
	for _, candidate := range []struct {
		key  string
		role access
	}{
		{c.APIKey, adminAccess}, {c.SearchKey, searchAccess}, {c.DownloadKey, downloadAccess},
	} {
		if subtle.ConstantTimeCompare([]byte(key), []byte(candidate.key)) == 1 {
			return candidate.role
		}
	}
	return anonymous
}

// Search calls are serialized by App.searchMu. Failure counters use failureLimiter.mu.
type minuteLimit struct {
	until time.Time
	used  int
}

func (l *minuteLimit) allow(now time.Time, limit int) bool {
	if !now.Before(l.until) {
		*l = minuteLimit{until: now.Add(time.Minute)}
	}
	if l.used >= limit {
		return false
	}
	l.used++
	return true
}

type failureLimiter struct {
	mu      sync.Mutex
	clients map[string]*minuteLimit
}

// Trust the socket peer only. Bound memory even when many different peers connect.
func (l *failureLimiter) blocked(addr string, failed bool) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.clients == nil {
		l.clients = make(map[string]*minuteLimit)
	}
	counter := l.clients[host]
	if counter == nil {
		if !failed {
			return false
		}
		if len(l.clients) >= 1024 {
			for k, v := range l.clients {
				if !now.Before(v.until) {
					delete(l.clients, k)
				}
			}
			if len(l.clients) >= 1024 {
				return true
			}
		}
		counter = &minuteLimit{}
		l.clients[host] = counter
	}
	if failed {
		return !counter.allow(now, 20)
	}
	return now.Before(counter.until) && counter.used >= 20
}
func limited(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	send(w, 429, map[string]string{"error": "too many requests"}, "application/json")
}
func forbidden(w http.ResponseWriter) {
	send(w, 403, map[string]string{"error": "insufficient permission"}, "application/json")
}
