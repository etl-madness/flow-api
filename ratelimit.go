package main

import (
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultLoginRateLimit  = 10
	defaultLoginRateWindow = time.Minute
	maxRateLimitBuckets    = 16384
)

type authRateLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

func (l *authRateLimiter) allow(key string, limit int, window time.Duration, now time.Time) (bool, time.Duration) {
	if limit <= 0 || window <= 0 || strings.TrimSpace(key) == "" {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.buckets == nil {
		l.buckets = make(map[string][]time.Time)
	}

	cutoff := now.Add(-window)
	if len(l.buckets) >= maxRateLimitBuckets {
		for k, times := range l.buckets {
			kept := times[:0]
			for _, ts := range times {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(l.buckets, k)
			} else {
				l.buckets[k] = kept
			}
		}
	}

	times := l.buckets[key]
	kept := times[:0]
	for _, ts := range times {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}

	if len(kept) >= limit {
		l.buckets[key] = kept
		retryAfter := kept[0].Add(window).Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter
	}

	kept = append(kept, now)
	l.buckets[key] = kept
	return true, 0
}

func clientIPFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (s *APIServer) authRateLimitConfig() (int, time.Duration, bool) {
	if s.cfg != nil {
		if s.cfg.DisableAuthRateLimit {
			return 0, 0, false
		}
		limit := s.cfg.LoginRateLimit
		window := s.cfg.LoginRateWindow
		if limit == 0 && window == 0 {
			return defaultLoginRateLimit, defaultLoginRateWindow, true
		}
		if limit <= 0 {
			return 0, 0, false
		}
		if window <= 0 {
			window = defaultLoginRateWindow
		}
		return limit, window, true
	}
	return defaultLoginRateLimit, defaultLoginRateWindow, true
}

// checkAuthRateLimit enforces per-IP (and optionally per-username) rate limiting on authentication endpoints.
func (s *APIServer) checkAuthRateLimit(r *http.Request, scope, username string) (bool, int) {
	limit, window, enabled := s.authRateLimitConfig()
	if !enabled {
		return true, 0
	}
	now := time.Now().UTC()
	ip := clientIPFromRequest(r)
	if ip != "" {
		if ok, retry := s.authLimiter.allow(scope+":ip:"+ip, limit, window, now); !ok {
			return false, int(math.Ceil(retry.Seconds()))
		}
	}
	if u := strings.ToLower(strings.TrimSpace(username)); u != "" {
		if ok, retry := s.authLimiter.allow(scope+":user:"+u, limit, window, now); !ok {
			return false, int(math.Ceil(retry.Seconds()))
		}
	}
	return true, 0
}
