package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Hakim-CS/go-docs-rag/keys"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/go-chi/httprate"
)

// KeyStore is the API key store as the server uses it (keys.Store).
type KeyStore interface {
	Authenticate(ctx context.Context, raw string) (keys.Key, error)
	Create(ctx context.Context, name string, scope keys.Scope) (string, keys.Key, error)
	List(ctx context.Context) ([]keys.Key, error)
	Revoke(ctx context.Context, id int64) error
}

// ProjectStore is the project store as the server uses it (projects.Store).
type ProjectStore interface {
	Create(ctx context.Context, name string) error
	Counts(ctx context.Context, name string) (projects.Counts, error)
	SetSources(ctx context.Context, name string, sources []string) (projects.Counts, error)
}

type keyCtxKey struct{}

// keyFrom returns the key the request authenticated with, if any.
func keyFrom(ctx context.Context) (keys.Key, bool) {
	k, ok := ctx.Value(keyCtxKey{}).(keys.Key)
	return k, ok
}

// refuseOtherSites stops a page on another site from reaching this server
// through a visitor's browser, which may run on the machine or network the
// server trusts. Cross-site requests that can change something are refused
// on every bind; clients that are not browsers don't send the headers this
// looks at. On a loopback bind, where every route is open, the Host must be
// a loopback name too: with DNS rebinding a foreign name points at
// 127.0.0.1, and the browser then sees one site. Other binds can't know
// their own names, so Host is not checked there.
func (s *Server) refuseOtherSites(next http.Handler) http.Handler {
	crossOrigin := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// URL.Hostname drops the port and the brackets of an IPv6 address.
		if s.loopback && !isLoopbackHost((&url.URL{Host: r.Host}).Hostname()) {
			http.Error(w, "this server only answers to localhost", http.StatusForbidden)
			return
		}
		if err := crossOrigin.Check(r); err != nil {
			http.Error(w, "requests from another site are refused", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authenticate checks a key sent as "Authorization: Bearer <key>". A key
// that is sent is always checked, on every bind: a wrong one is 401, never
// treated as no key. A key anywhere else (the query string, another
// header) is not looked at: URLs end up in logs and browser history.
// Without a key store (no database) there is nothing to check against,
// and the header is ignored.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, sent := bearerToken(r)
		if !sent || s.keys == nil {
			next.ServeHTTP(w, r)
			return
		}
		k, err := s.keys.Authenticate(r.Context(), raw)
		if errors.Is(err, keys.ErrUnauthorized) {
			unauthorized(w, "invalid API key")
			return
		}
		if err != nil {
			// Not a 401: the key may be fine and the database down.
			s.serverError(w, r, err, "checking the API key failed")
			return
		}
		if st := stateFrom(r.Context()); st != nil {
			st.keyID = k.ID
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), keyCtxKey{}, k)))
	})
}

// bearerToken returns the token of an "Authorization: Bearer" header (the
// scheme is case-insensitive). Another scheme counts as no key.
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	return strings.TrimSpace(token), true
}

// require lets a request through to a route that needs scope need. A
// loopback bind opens every route: only this machine can connect.
// PUBLIC_READ opens the read routes. Otherwise the request's key must
// allow need: no key is 401, a key with too small a scope 403.
func (s *Server) require(need keys.Scope) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.loopback || (need == keys.Read && s.publicRead) {
				next.ServeHTTP(w, r)
				return
			}
			k, ok := keyFrom(r.Context())
			if !ok {
				unauthorized(w, "this route needs an API key: send Authorization: Bearer <key>")
				return
			}
			if !k.Scope.Allows(need) {
				article := "a"
				if need == keys.Admin {
					article = "an"
				}
				http.Error(w, fmt.Sprintf("this route needs %s %s key", article, need), http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, msg, http.StatusUnauthorized)
}

// limit allows perMin requests per minute over every route it wraps, per
// key when the request authenticated with one (authenticate runs first),
// otherwise per client IP. The IP is the TCP peer (RemoteAddr), not
// X-Forwarded-For, which a client can forge; behind a reverse proxy every
// request without a key shares the proxy's budget.
func limit(perMin int) func(http.Handler) http.Handler {
	return httprate.LimitBy(perMin, time.Minute, func(r *http.Request) (string, error) {
		if k, ok := keyFrom(r.Context()); ok {
			return "key:" + strconv.FormatInt(k.ID, 10), nil
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		return "ip:" + httprate.CanonicalizeIP(host), nil
	})
}

// logAccessMode says once, at startup, how open the server is. A reverse
// proxy on the same host that forwards to a loopback bind makes every
// route open to whoever reaches the proxy; keys_required=false shows it.
func (s *Server) logAccessMode() {
	s.logger.Info("http access", "keys_required", !s.loopback, "public_read", s.publicRead)
	if !s.loopback && s.keys == nil {
		s.logger.Warn("API keys can't be checked without a database",
			"effect", "only the read routes work, and only with PUBLIC_READ")
	}
}

// isLoopbackAddr reports whether a listen address only accepts local
// connections. ":8080" and "0.0.0.0:8080" listen on every interface.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && isLoopbackHost(host)
}

// isLoopbackHost reports whether host, without a port, names this machine:
// localhost or a loopback IP.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
