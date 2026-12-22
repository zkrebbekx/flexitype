package httpapi

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zkrebbekx/flexitype/application"
	"github.com/zkrebbekx/flexitype/application/uow"
	"github.com/zkrebbekx/flexitype/pkg/logger"
	"github.com/zkrebbekx/flexitype/pkg/metrics"
	"github.com/zkrebbekx/flexitype/pkg/ratelimit"
	"github.com/zkrebbekx/flexitype/pkg/serviceaccount"
	"github.com/zkrebbekx/flexitype/pkg/ulid"
)

// withInteractors builds one interactor set per request — one dataloader
// generation shared by everything the request touches — and stows it on the
// context for handlers to pull via application.FromContext.
func withInteractors(factory application.Factory) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := application.WithInteractors(r.Context(), factory.New(r.Context()))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// withTimeZone stamps the deployment's calendar zone on the request context,
// so `today` and `now` in dependency rules and dynamic defaults resolve
// against the configured day rather than UTC.
//
// It belongs here rather than where the interactor set is built: the set
// carries no context of its own, and every interactor method takes a ctx from
// its caller — which, for the API, is the request context this middleware
// owns. A caller that already chose a zone keeps it, which is how a host
// serves tenants in different zones from one process.
func withTimeZone(loc *time.Location) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if loc == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if !uow.HasTimeZone(ctx) {
				ctx = uow.WithTimeZone(ctx, loc)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// withClock stamps a pinned evaluation clock on the request context, so
// `today` and `now` resolve against a chosen instant rather than the wall
// clock. Tests and simulations only; a nil clock is the common case and adds
// no handler. A caller that already stamped a clock keeps it, matching
// withTimeZone.
func withClock(now func() time.Time) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if now == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if !uow.HasClock(ctx) {
				ctx = uow.WithClock(ctx, now)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// consoleThemeScriptHash is the SHA-256 of the inline pre-paint theme <script>
// in web/index.html (which Vite copies verbatim into the served index.html).
// Pinning its hash in script-src lets the console keep that one inline script
// WITHOUT 'unsafe-inline', so an injected inline script is blocked. A test
// recomputes this from web.IndexHTML and fails if it drifts.
const consoleThemeScriptHash = "'sha256-s3Q8xUUXR+swI8/f9WrZoqSTuYLHw84CXgtIw0hXP2Q='"

// securityCSP is the Content-Security-Policy applied to every response. It
// keeps the console's script, data-fetching and framing pinned to its own
// origin. script-src allows only 'self', the pinned hash of the inline theme
// script, and 'wasm-unsafe-eval' (for the in-browser playground build) — no
// 'unsafe-inline', so injected inline scripts are refused. style-src keeps
// 'unsafe-inline' because Vue binds inline style attributes and index.html
// ships an inline boot <style> (styles are a far weaker injection vector).
// Handlers that serve raw uploads (media) override this with a stricter,
// content-free policy.
const securityCSP = "default-src 'self'; " +
	"script-src 'self' " + consoleThemeScriptHash + " 'wasm-unsafe-eval'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self' data:; " +
	"connect-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

// securityHeaders sets defensive response headers on every response — console
// and API alike: nosniff stops content-type guessing, DENY blocks framing
// (clickjacking), no-referrer keeps URLs (which carry media keys and ids) out
// of the Referer header, and the CSP is the origin lockdown above.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", securityCSP)
		next.ServeHTTP(w, r)
	})
}

type scopesKey struct{}

// scopesFromContext returns the authenticated account's scopes. In
// development mode (auth disabled) it returns admin so every surface is
// reachable.
func scopesFromContext(ctx context.Context) []serviceaccount.Scope {
	if s, ok := ctx.Value(scopesKey{}).([]serviceaccount.Scope); ok {
		return s
	}
	return []serviceaccount.Scope{serviceaccount.ScopeAdmin}
}

// hasScope reports whether the request's account holds a scope (admin
// implies all).
func hasScope(ctx context.Context, want serviceaccount.Scope) bool {
	for _, s := range scopesFromContext(ctx) {
		if s == want || s == serviceaccount.ScopeAdmin {
			return true
		}
	}
	return false
}

// requireAdmin gates the provisioning endpoints on the admin scope. Note that
// `admin` is a platform-operator (global) privilege, not a tenant-admin one:
// the provisioning control plane takes the target tenant from the request, so
// an admin-scoped caller can provision in, and enumerate, any tenant. This is
// intentional and documented (docs/configuration.md) — issue only to trusted
// operators, never to per-tenant admins.
func (s *server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !hasScope(r.Context(), serviceaccount.ScopeAdmin) {
		writeForbidden(w, "missing scope admin")
		return false
	}
	return true
}

// authenticate resolves the bearer token to a service account, stamping
// actor, tenant and scopes onto the request context. A nil authenticator
// disables authentication (development mode) and runs as the system actor
// on the default tenant with admin scope.
// accessFor derives the principal's field-level permissions. An admin (or an
// account with no field restrictions) gets full access; otherwise the declared
// per-attribute levels apply.
//
// An account naming a role that no longer exists is denied every attribute.
// A missing role contributes no permissions, and an empty map otherwise reads
// as "unrestricted" — so deleting a role would have converted every account
// restricted only by it into one with full field access, silently and with no
// change to the account row. The API refuses to delete a role that accounts
// still name (see admin.DeleteRole); this is the second line, covering a row
// edited directly in the database and the window inside a race.
// The rule itself lives in uow.AccessFromPermissions, so the admin
// effective-permissions view answers with what this path enforces rather than
// with a map enforcement may ignore.
func accessFor(account serviceaccount.Account) uow.Access {
	return uow.AccessFromPermissions(
		account.HasScope(serviceaccount.ScopeAdmin),
		len(account.UnresolvedRoles),
		account.FieldPermissions)
}

func authenticate(auth serviceaccount.Authenticator, log *logger.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if auth == nil {
				next.ServeHTTP(w, r.WithContext(devPrincipal(r.Context())))
				return
			}
			account, ok := resolveAccount(w, r, auth, log)
			if !ok {
				return
			}
			next.ServeHTTP(w, r.WithContext(accountPrincipal(r.Context(), account)))
		})
	}
}

// devPrincipal is the request context in development mode (auth disabled).
// It stamps the admin principal EXPLICITLY — scopes and field access — so no
// request relies on the implicit context defaults; the trust boundary is set
// here in one place rather than fanned out to every reader.
func devPrincipal(ctx context.Context) context.Context {
	if ri := reqInfoFromContext(ctx); ri != nil {
		ri.actor = "dev"
	}
	ctx = uow.WithActor(ctx, uow.Actor{Name: "dev", Kind: uow.ActorSystem})
	ctx = context.WithValue(ctx, scopesKey{}, []serviceaccount.Scope{serviceaccount.ScopeAdmin})
	return uow.WithAccess(ctx, uow.Access{Admin: true})
}

// resolveAccount authenticates the bearer token and checks the scope that
// the method needs. On failure it writes the 401 or 403 and reports false.
func resolveAccount(w http.ResponseWriter, r *http.Request, auth serviceaccount.Authenticator, log *logger.Logger) (serviceaccount.Account, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		writeUnauthorized(w, "missing bearer token")
		return serviceaccount.Account{}, false
	}
	// Prefer the context-aware form so the request's cancellation, deadline
	// and trace reach the credential lookup (a per-request SQL query for the
	// database-backed store); fall back for any Authenticator that predates
	// it.
	var account serviceaccount.Account
	var err error
	if ctxAuth, ok := auth.(serviceaccount.AuthenticatorCtx); ok {
		account, err = ctxAuth.AuthenticateCtx(r.Context(), token)
	} else {
		account, err = auth.Authenticate(token)
	}
	if err != nil {
		log.Warn().Err(err).Msg("authentication failed")
		writeUnauthorized(w, "invalid credentials")
		return serviceaccount.Account{}, false
	}
	required := serviceaccount.ScopeWrite
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		required = serviceaccount.ScopeRead
	}
	if !account.HasScope(required) {
		writeForbidden(w, "missing scope "+string(required))
		return serviceaccount.Account{}, false
	}
	return account, true
}

// accountPrincipal is the request context of an authenticated account.
func accountPrincipal(ctx context.Context, account serviceaccount.Account) context.Context {
	// THE TENANT COMES FROM THE TOKEN. No header, no parameter, no
	// exception: it is the property every other guarantee here rests on,
	// and a request that could name its own tenant would make "no
	// cross-tenant read" a thing to verify rather than a thing that holds.
	tenant := account.Tenant()

	if ri := reqInfoFromContext(ctx); ri != nil {
		ri.actor = account.Name
		ri.tenant = tenant.String()
	}
	ctx = uow.WithActor(ctx, uow.Actor{
		ID:   account.ID,
		Name: account.Name,
		Kind: uow.ActorServiceAccount,
	})
	ctx = uow.WithTenant(ctx, tenant)
	ctx = context.WithValue(ctx, scopesKey{}, account.Scopes)
	return uow.WithAccess(ctx, accessFor(account))
}

// preAuthRateLimit throttles by client address BEFORE authentication.
//
// The per-account and per-tenant limiters sit after authenticate, which writes
// 401 without calling next — so a failed authentication was never throttled at
// all. Each bad bearer token costs a SQL round trip against
// flexitype_service_account plus a constant-time hash, and only SUCCESSFUL
// authentications are cached, so every attempt was a fresh database hit. An
// unauthenticated attacker could exhaust the connection pool with a loop, and
// token brute-force had no throttle whatever. The ceilings that exist cannot
// apply: the principal is unknown until after the check they sit behind.
//
// Keyed on the client address, which is the only identifier available before
// a credential is resolved. Rejections are counted on the same rate-limit
// metric as the others, so the condition is visible on the dashboard an
// operator already has.
//
// It bounds FAILED authentications: a token is taken up front and refunded
// unless the response is 401. The bucket therefore counts what it is there to
// bound, and a proxy that collapses many clients onto one address no longer
// caps their successful traffic.
func preAuthRateLimit(limiter *ratelimit.Limiter, m *metrics.Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if limiter == nil {
				next.ServeHTTP(w, r)
				return
			}
			key := clientKey(r)
			ok, retry := limiter.Allow(key)
			if ok {
				// The token is charged to the OUTCOME, not to the request.
				// Charging every request made this a ceiling on ALL traffic:
				// behind an ingress or a Cluster-policy LoadBalancer every
				// request appears to come from one address, so 20 rps
				// throttled healthy authenticated clients that were well
				// inside their per-account and per-tenant budgets. Only an
				// authentication FAILURE keeps the token.
				rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
				next.ServeHTTP(rec, r)
				if rec.status != http.StatusUnauthorized {
					limiter.Refund(key)
				}
				return
			}
			m.CountRateLimitReject(uow.TenantFromContext(r.Context()).String())
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
			var body errorBody
			body.Error.Code = "RATE_LIMITED"
			body.Error.Message = "rate limit exceeded; retry later"
			writeJSON(w, http.StatusTooManyRequests, body)
		})
	}
}

// clientKey identifies the caller before authentication.
//
// RemoteAddr is used rather than X-Forwarded-For: a header is attacker-
// supplied, so trusting it would let one client spread its attempts across
// unlimited keys and defeat the limiter entirely. Behind a proxy this keys on
// the proxy, which is a ceiling on aggregate unauthenticated traffic rather
// than a per-client one — a real limit on failed authentications, and stated
// in the documentation rather than left to be discovered.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// rateLimit throttles requests per service account using a token bucket.
// It runs after authenticate, so the account and tenant are on the context;
// unauthenticated (development) requests key on a single shared bucket. A
// rejected request gets 429 with a Retry-After header and is counted per
// tenant. A nil limiter disables throttling.
func rateLimit(limiter, tenantLimiter *ratelimit.Limiter, m *metrics.Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if limiter == nil && tenantLimiter == nil {
				next.ServeHTTP(w, r)
				return
			}
			tenant := uow.TenantFromContext(r.Context()).String()
			m.CountTenantRequest(tenant)
			if ok, retry := allowRequest(r, tenant, limiter, tenantLimiter); !ok {
				m.CountRateLimitReject(tenant)
				w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
				var body errorBody
				body.Error.Code = "RATE_LIMITED"
				body.Error.Message = "rate limit exceeded; retry later"
				writeJSON(w, http.StatusTooManyRequests, body)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// allowRequest takes a token from the tenant bucket, then from the account
// bucket. A nil limiter allows everything.
func allowRequest(r *http.Request, tenant string, limiter, tenantLimiter *ratelimit.Limiter) (bool, time.Duration) {
	// The aggregate tenant ceiling is checked first. Without it a tenant
	// multiplied its effective rate by the number of service accounts it
	// created, because the per-account limiter below has no view of the
	// total.
	if tenantLimiter != nil {
		if ok, retry := tenantLimiter.Allow(tenant); !ok {
			return false, retry
		}
	}
	// Key on the account when authenticated; otherwise per tenant.
	if limiter != nil {
		key := uow.ActorFromContext(r.Context()).ID
		if key == "" {
			key = tenant
		}
		if ok, retry := limiter.Allow(key); !ok {
			return false, retry
		}
	}
	return true, 0
}

func writeUnauthorized(w http.ResponseWriter, msg string) {
	var body errorBody
	body.Error.Code = "UNAUTHENTICATED"
	body.Error.Message = msg
	writeJSON(w, http.StatusUnauthorized, body)
}

func writeForbidden(w http.ResponseWriter, msg string) {
	var body errorBody
	body.Error.Code = "FORBIDDEN"
	body.Error.Message = msg
	writeJSON(w, http.StatusForbidden, body)
}

// reqInfo carries per-request correlation fields. The logger stamps a pointer
// on the context before authentication runs; authenticate fills in the tenant
// and actor so the single request log line can carry them (the authenticated
// context only flows downstream, not back up to the outer logger).
type reqInfo struct {
	id     string
	tenant string
	actor  string
}

type reqInfoKey struct{}

func reqInfoFromContext(ctx context.Context) *reqInfo {
	if ri, ok := ctx.Value(reqInfoKey{}).(*reqInfo); ok {
		return ri
	}
	return nil
}

// signedMediaPrefix is the path prefix of the signed-media route. The rest of
// that path is a BEARER CAPABILITY: anyone holding it can fetch the bytes with
// no credential. It is defined here, beside the redaction that depends on it,
// so the route and the redaction cannot drift apart.
const signedMediaPrefix = "/media/signed/"

// loggablePath is the request path with any credential removed.
//
// A request path is normally safe to log, and useful. The signed-media path is
// the exception: the token IS the credential, so logging the path handed the
// object to anyone who can read the log — a log aggregator, a SIEM, a support
// engineer, a log-shipping vendor — for the rest of the token's life, which is
// up to 24 hours. The project rule is that no credential reaches a log line.
//
// The prefix is matched on the raw path rather than on the resolved route, so
// the redaction holds even when routing never matched — the route is not
// registered at all when signed links are disabled, and a valid token sent to
// that build would otherwise be logged in full.
func loggablePath(r *http.Request) string {
	if token, found := strings.CutPrefix(r.URL.Path, signedMediaPrefix); found && token != "" {
		return signedMediaPrefix + "[redacted]"
	}
	return r.URL.Path
}

// requestLogger emits one structured line per request, with a generated
// request id (also returned in the X-Request-Id header) and, once
// authenticated, the tenant and actor.
func requestLogger(log *logger.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// It measures elapsed time, which needs the real monotonic clock. A pinned
			// evaluation clock would report every duration as zero.
			// ast-grep-ignore: no-time-now-in-library
			start := time.Now()
			ri := &reqInfo{id: ulid.New().String()}
			w.Header().Set("X-Request-ID", ri.id)
			ctx := context.WithValue(r.Context(), reqInfoKey{}, ri)
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r.WithContext(ctx))
			ev := log.Info().
				Str("request_id", ri.id).
				Str("method", r.Method).
				Str("path", loggablePath(r)).
				Int("status", rec.status).
				// It measures elapsed time, which needs the real monotonic clock. A pinned
				// evaluation clock would report every duration as zero.
				// ast-grep-ignore: no-time-now-in-library
				Dur("duration", time.Since(start))
			if ri.tenant != "" {
				ev = ev.Str("tenant", ri.tenant)
			}
			if ri.actor != "" {
				ev = ev.Str("actor", ri.actor)
			}
			ev.Msg("request")
		})
	}
}

// recoverer converts handler panics into 500s instead of dropping the
// connection.
func recoverer(log *logger.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					log.Error().Any("panic", rec).Str("path", loggablePath(r)).Msg("handler panic")
					var body errorBody
					body.Error.Code = "INTERNAL"
					body.Error.Message = "internal error"
					writeJSON(w, http.StatusInternalServerError, body)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter

	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Flush forwards to the underlying writer so streaming responses (the
// SSE events tail) work through the request logger.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
