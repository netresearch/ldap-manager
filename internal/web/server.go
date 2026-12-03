package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/csrf"
	"github.com/gofiber/fiber/v3/middleware/helmet"
	"github.com/gofiber/fiber/v3/middleware/session"
	fiberstatic "github.com/gofiber/fiber/v3/middleware/static"
	"github.com/gofiber/storage/bbolt/v2"
	"github.com/gofiber/storage/memory/v2"
	ldap "github.com/netresearch/simple-ldap-go"
	"github.com/rs/zerolog/log"
	bolt "go.etcd.io/bbolt"

	"github.com/lufox-digital/ldap-manager/internal/ldap_cache"
	"github.com/lufox-digital/ldap-manager/internal/options"
	"github.com/lufox-digital/ldap-manager/internal/web/static"
	"github.com/lufox-digital/ldap-manager/internal/web/templates"
)

// App represents the main web application structure.
// Encapsulates LDAP config, readonly client, cache, session store, template cache, Fiber framework.
// Provides centralized auth, caching, and HTTP request handling.
// When ReadonlyUser is not configured, ldapReadonly and ldapCache are nil;
// all interactive LDAP operations use the logged-in user's own credentials.
type App struct {
	ldapConfig   ldap.Config
	ldapOpts     []ldap.Option       // LDAP client options (TLS, logging)
	ldapReadonly *ldap.LDAP          // Service account client (nil when not configured)
	ldapCache    *ldap_cache.Manager // Background cache (nil when no service account)
	adminGroupDN string              // Group whose members may see the password-expiry roster (empty => adminCount only)

	// adminCheck resolves whether a viewer DN is an admin. Nil in production,
	// where isAdmin is used. Tests inject it to exercise the admit path and
	// the handler behind RequireAdmin, which is otherwise unreachable because
	// a DN-addressable admin cache entry cannot be built outside the LDAP
	// package (User.DN is unexported).
	adminCheck func(userDN string) bool
	// expiryResolver overrides ldapReadonly as the roster's data source. Nil in
	// production; tests inject a fake to drive the handler without a directory.
	expiryResolver expiryResolver
	sessionStore   *session.Store
	templateCache  *TemplateCache
	csrfHandler    fiber.Handler
	fiber          *fiber.App
	rateLimiter    *RateLimiter  // Rate limiter for authentication endpoints
	stopCacheLog   chan struct{} // Stops periodicCacheLogging goroutine
	pinnedStore    *PinnedStore  // Per-user pinned-items store (spec §6.5)
	pinnedDB       *bolt.DB      // Underlying bbolt handle for pinnedStore (nil when in-memory)
}

// pinnedStorePath returns the bbolt file path for the per-user pinned
// store.
//
// Precedence:
//  1. Explicit opts.PinnedPath — used verbatim (set via --pinned-path /
//     PINNED_PATH). Sentinel values "none" / "off" / "disabled" return
//     "" so the caller knows to skip opening the store entirely.
//  2. Session-storage path with a `.pinned` suffix when the caller
//     configured one. bbolt holds an exclusive lock per file, so the
//     pinned store must not share the session file.
//  3. "pinned.bbolt" relative to process cwd as a last-resort default.
//     Read-only working directories (common in containers) should set
//     PinnedPath explicitly to avoid a boot failure.
func pinnedStorePath(sessionPath, pinnedPath string) string {
	switch strings.ToLower(strings.TrimSpace(pinnedPath)) {
	case "none", "off", "disabled":
		return ""
	case "":
		// fall through to auto-placement
	default:
		return pinnedPath
	}

	if sessionPath == "" {
		return "pinned.bbolt"
	}

	return sessionPath + ".pinned"
}

func getSessionStorage(opts *options.Opts) fiber.Storage {
	if opts.PersistSessions {
		return bbolt.New(bbolt.Config{
			Database: opts.SessionPath,
			Bucket:   "sessions",
			Reset:    false,
		})
	}

	return memory.New()
}

// createSessionStore creates session store with configuration from options
func createSessionStore(opts *options.Opts) *session.Store {
	return session.NewStore(session.Config{
		Storage:        getSessionStorage(opts),
		IdleTimeout:    opts.SessionDuration,
		CookieHTTPOnly: true,
		CookieSameSite: "Strict",          // Strict for maximum security with proxy trust enabled
		CookieSecure:   opts.CookieSecure, // Configurable based on HTTPS availability
	})
}

// createFiberApp creates and configures a new Fiber application.
//
// The trust list comes from --trusted-proxies / TRUSTED_PROXIES and defaults
// to loopback plus the Docker bridge range. It governs two things at once:
// Scheme(), which the CSRF middleware compares against the browser's Origin,
// and IP(), which the login rate limiter counts against. Widening it lets a
// trusted peer name its own client IP, so the default stays narrow and a
// proxy on another network is named explicitly.
func createFiberApp(opts *options.Opts) *fiber.App {
	f := fiber.New(fiber.Config{
		AppName:      "netresearch/ldap-manager",
		BodyLimit:    4 * 1024,
		ErrorHandler: handle500,
		TrustProxy:   true,
		TrustProxyConfig: fiber.TrustProxyConfig{
			Proxies: opts.TrustedProxies,
		},
		ProxyHeader: fiber.HeaderXForwardedFor,
	})
	setupMiddleware(f)

	return f
}

// serviceAccountLDAPConfig is the configuration of the long-lived service
// account client: the shared LDAP settings plus the connection pool from the
// LDAP_POOL_* options. It is a copy, so opts.LDAP keeps no pool and the
// per-request clients built from it in getUserLDAP and authenticateUser do
// not each warm a pool of their own.
func serviceAccountLDAPConfig(opts *options.Opts) ldap.Config {
	cfg := opts.LDAP
	cfg.Pool = opts.LDAPPoolConfig()

	return cfg
}

// warnLDAPTLSSettings logs a startup warning for each LDAP TLS setting that
// weakens the connection or has no effect.
func warnLDAPTLSSettings(opts *options.Opts, logger *slog.Logger) {
	if opts.TLSSkipVerify {
		logger.Warn("TLS certificate verification is disabled - use only for development!")
	}
	if insecure := opts.InsecureTLSCipherSuiteNames(); len(insecure) > 0 {
		logger.Warn("LDAP TLS cipher suites without forward secrecy or with known weaknesses are enabled",
			slog.Any("cipher_suites", insecure))
	}
	if opts.TLSMinVersion != 0 && opts.TLSMinVersion < tls.VersionTLS12 {
		logger.Warn("LDAP TLS minimum version is below TLS 1.2",
			slog.String("min_version", tls.VersionName(opts.TLSMinVersion)))
	}
	if !strings.HasPrefix(strings.ToLower(opts.LDAP.Server), "ldaps://") {
		logger.Warn("LDAP TLS settings have no effect: LDAP_SERVER does not use ldaps://",
			slog.String("server", opts.LDAP.Server))
	}
}

// NewApp creates a new web application instance with the provided configuration options.
// It initializes the LDAP configuration, readonly client (if configured), session management,
// template cache, Fiber web server, and registers all routes.
// Returns a configured App instance ready to start serving requests via Listen().
//
// When ReadonlyUser is not configured, the app operates without a service account:
// all LDAP operations use the logged-in user's own credentials, and
// the background cache is disabled.
func NewApp(opts *options.Opts) (*App, error) {
	logger := slog.Default()

	// Build LDAP client options
	ldapOpts := []ldap.Option{ldap.WithLogger(logger)}

	// Add the LDAPS TLS configuration when any LDAP_TLS_* option is set. Without
	// one, the client keeps the crypto/tls defaults.
	//
	// TLSSkipVerify defaults to false and is only ever set by the operator through
	// LDAP_TLS_SKIP_VERIFY / --tls-skip-verify (see internal/options/app.go). It is not
	// derived from request data, and enabling it emits a startup warning.
	if opts.HasLDAPTLSSettings() {
		tlsConfig, err := opts.LDAPTLSConfig()
		if err != nil {
			return nil, err
		}
		warnLDAPTLSSettings(opts, logger)
		ldapOpts = append(ldapOpts, ldap.WithTLS(tlsConfig))
	}

	// Create readonly LDAP client only when service account is configured
	var ldapReadonly *ldap.LDAP
	var ldapCache *ldap_cache.Manager

	if opts.ReadonlyUser != "" && opts.ReadonlyPassword != "" {
		if opts.PoolMaxLifetime != options.DefaultPoolMaxLifetime {
			log.Warn().
				Dur("pool_max_lifetime", opts.PoolMaxLifetime).
				Msg("LDAP_POOL_MAX_LIFETIME / --pool-max-lifetime has no effect: the connection pool " +
					"keeps no connection age and closes connections only after the idle time or a failed health check")
		}

		var err error
		ldapReadonly, err = ldap.New(
			serviceAccountLDAPConfig(opts),
			opts.ReadonlyUser,
			opts.ReadonlyPassword,
			ldapOpts...,
		)
		if err != nil {
			return nil, err
		}

		ldapCache = ldap_cache.New(ldapReadonly)
		log.Info().Msg("Service account configured, background cache enabled")
	} else {
		log.Info().Msg("No service account configured, using per-user LDAP credentials")
	}

	sessionStore := createSessionStore(opts)
	templateCache := NewTemplateCache(DefaultTemplateCacheConfig())
	f := createFiberApp(opts)
	csrfHandler := createCSRFConfig(opts, sessionStore)

	// Per-user PinnedStore (spec §6.5). bbolt keeps an exclusive lock on
	// the file, so we cannot reuse the session bbolt file; instead we
	// place the pinned store next to it with a `.pinned` suffix. When
	// sessions are in-memory, the default "pinned.bbolt" path is used so
	// pins survive restarts in dev mode too. Callers on read-only
	// filesystems can override with --pinned-path=/writable/path, or
	// disable persistence entirely with --pinned-path=none.
	//
	// When the store cannot be opened (explicit "none", unreadable
	// path, permission denied on a read-only volume) we log a warning
	// and continue with a nil store — the handlers nil-guard the call
	// sites and the drawer simply hides the pin star. Pinning becoming
	// a no-op is a much better failure mode than refusing to boot.
	pinnedPath := pinnedStorePath(opts.SessionPath, opts.PinnedPath)
	var (
		pinnedDB    *bolt.DB
		pinnedStore *PinnedStore
	)
	if pinnedPath == "" {
		log.Info().Msg("pinned store disabled (--pinned-path=none); pin UI will be hidden")
	} else {
		db, openErr := bolt.Open(pinnedPath, 0o600, &bolt.Options{Timeout: 2 * time.Second})
		if openErr != nil {
			log.Warn().
				Err(openErr).
				Str("path", pinnedPath).
				Msg("failed to open pinned store; continuing without persistent pinning " +
					"(read-only filesystem? set --pinned-path=/writable/path or " +
					"--pinned-path=none to silence)")
		} else {
			store, initErr := NewPinnedStore(db)
			if initErr != nil {
				_ = db.Close()
				log.Warn().
					Err(initErr).
					Str("path", pinnedPath).
					Msg("failed to init pinned store bucket; continuing without persistent pinning")
			} else {
				pinnedDB = db
				pinnedStore = store
			}
		}
	}

	a := &App{
		ldapConfig:    opts.LDAP,
		ldapOpts:      ldapOpts,
		ldapReadonly:  ldapReadonly,
		ldapCache:     ldapCache,
		adminGroupDN:  opts.AdminGroupDN,
		templateCache: templateCache,
		sessionStore:  sessionStore,
		csrfHandler:   csrfHandler,
		fiber:         f,
		rateLimiter:   NewRateLimiter(DefaultRateLimiterConfig()),
		stopCacheLog:  make(chan struct{}),
		pinnedStore:   pinnedStore,
		pinnedDB:      pinnedDB,
	}

	// Setup all routes
	a.setupRoutes()

	return a, nil
}

// setupMiddleware configures all middleware for the Fiber app
func setupMiddleware(f *fiber.App) {
	// Security Headers Middleware with full protection
	// Proxy trust configuration ensures cookies work correctly with HTTPS termination
	f.Use(helmet.New(helmet.Config{
		XSSProtection:         "1; mode=block",
		ContentTypeNosniff:    "nosniff",
		XFrameOptions:         "DENY",
		HSTSMaxAge:            31536000, // 1 year
		HSTSExcludeSubdomains: false,
		HSTSPreloadEnabled:    true,
		ContentSecurityPolicy: "default-src 'self'; style-src 'self'; " +
			"script-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; " +
			"frame-ancestors 'none'; base-uri 'self'; form-action 'self';",
		CrossOriginOpenerPolicy:   "same-origin",
		CrossOriginResourcePolicy: "same-origin",
		ReferrerPolicy:            "strict-origin-when-cross-origin", // Required for CSRF referer validation
		// Note: CrossOriginEmbedderPolicy defaults to "require-corp" which breaks browser extensions
		// We remove it in the middleware below since Fiber's helmet doesn't support disabling it
	}))

	// Remove Cross-Origin-Embedder-Policy header - "require-corp" breaks browser extensions (Bitwarden)
	// Fiber's helmet middleware doesn't support disabling COEP (empty string gets overwritten with default)
	f.Use(func(c fiber.Ctx) error {
		err := c.Next()
		c.Response().Header.Del("Cross-Origin-Embedder-Policy")

		return err
	})

	f.Use(compress.New(compress.Config{
		Level: compress.LevelBestSpeed,
	}))

	f.Use("/static", fiberstatic.New("", fiberstatic.Config{
		FS:            static.Static,
		MaxAge:        24 * 60 * 60,
		CacheDuration: 10 * time.Second,
	}))
}

// csrfCookieName is the cookie the CSRF middleware sets and reads back.
const csrfCookieName = "csrf_"

// secureCookieWithheld reports whether a rejected request carries the
// signature of issue #678: the cookies are marked Secure, the request reached
// us over plain HTTP, and no CSRF cookie came back. A browser discards a
// Secure cookie that is set over http:// from any address other than
// loopback, so the token in the form can never match and every login fails
// with "csrf: token invalid".
//
// The predicate deliberately tests the missing cookie rather than the scheme
// alone. Two working setups also have a non-https scheme and must not be
// warned about: a loopback browser (a secure context, so the cookie IS sent)
// and a TLS terminator outside TrustProxyConfig.Proxies (the browser speaks
// HTTPS and sends the cookie, while Scheme() still reads "http").
func secureCookieWithheld(c fiber.Ctx, cookieSecure bool) bool {
	return cookieSecure && c.Cookies(csrfCookieName) == "" && c.Scheme() != "https"
}

// createCSRFConfig creates and returns CSRF middleware configuration
// Uses session-based storage to ensure CSRF tokens persist across requests
// and survive container restarts when PersistSessions is enabled.
func createCSRFConfig(opts *options.Opts, sessionStore *session.Store) fiber.Handler {
	return csrf.New(csrf.Config{
		Extractor:      extractors.FromForm("csrf_token"),
		CookieName:     csrfCookieName,
		CookieSameSite: "Strict",          // Strict for maximum security with proxy trust enabled
		CookieSecure:   opts.CookieSecure, // Configurable based on HTTPS availability
		CookieHTTPOnly: true,
		IdleTimeout:    time.Hour,
		KeyGenerator:   csrf.ConfigDefault.KeyGenerator,
		Session:        sessionStore, // Use session-based CSRF storage for persistence
		ErrorHandler: func(c fiber.Ctx, err error) error {
			log.Warn().Err(err).Msg("CSRF validation failed")

			// Name the actual cause, which "csrf: token invalid" hides. The
			// operator otherwise has no path from the message to the setting.
			if secureCookieWithheld(c, opts.CookieSecure) {
				log.Warn().Msg("no CSRF cookie was sent: cookies are marked Secure " +
					"(COOKIE_SECURE=true) and this request arrived over plain HTTP, so the " +
					"browser discarded them. Serve the app over HTTPS, or set " +
					"COOKIE_SECURE=false for a plain-HTTP deployment.")
			}

			c.Status(fiber.StatusForbidden)
			c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)

			return templates.FourOhThree("CSRF token validation failed").Render(c.Context(), c.Response().BodyWriter())
		},
	})
}

// setupRoutes configures all routes for the application
func (a *App) setupRoutes() {
	f := a.fiber

	// Public routes (no authentication required)
	// Rate limiting applied to login to prevent brute force attacks
	f.All("/login", a.rateLimiter.Middleware(), a.csrfHandler, a.loginHandler)

	// Health check endpoints (no authentication required, no CSRF needed)
	f.Get("/health", a.healthHandler)
	f.Get("/health/ready", a.readinessHandler)
	f.Get("/health/live", a.livenessHandler)

	// Template cache stats endpoint for monitoring (authenticated)
	f.Get("/debug/cache", a.RequireAuth(), a.cacheStatsHandler)

	// LDAP connection pool stats endpoint for monitoring (authenticated)
	f.Get("/debug/ldap-pool", a.RequireAuth(), a.poolStatsHandler)

	// Protected routes with template caching for GET requests
	protected := f.Group("/", a.RequireAuth(), a.csrfHandler)

	// Apply template caching middleware to read-only list endpoints.
	// NOTE: list pages expose the session-scoped CSRF token via the
	// data-csrf attribute (consumed by v2-bulk.js, issue #652), so their
	// HTML must never be STORED in the template cache. Today that holds:
	// the middleware only serves entries, and only the graph views (no
	// tokens) store via RenderWithCache.
	cacheable := protected.Group("/", a.templateCacheMiddleware())
	cacheable.Get("/", a.handleHomeV2)
	cacheable.Get("/users", a.handleUsersV2)
	cacheable.Get("/groups", a.handleGroupsV2)
	cacheable.Get("/computers", a.handleComputersV2)

	// Detail pages contain CSRF tokens in forms — must NOT be cached
	// to avoid serving stale tokens that cause 403 on form submission
	protected.Get("/users/*", a.handleUserV2)
	protected.Get("/groups/*", a.handleGroupV2)
	protected.Get("/computers/*", a.handleComputerV2)

	// JSON search index for the command palette (spec §6.1); ETag-cached
	// in-handler so template-cache middleware is not needed.
	protected.Get("/api/search-index.json", a.handleSearchIndex)

	// Relationship graph JSON (spec §4.1) — same ETag pattern as
	// /api/search-index.json.
	protected.Get("/api/graph.json", a.handleGraphJSON)

	// Graph view page (spec §6.6); same data shape as /api/graph.json,
	// rendered as HTML for in-browser navigation.
	protected.Get("/graph", a.handleGraphV2)

	// Password-expiry roster (issue #628). Admin-only, and uncached: expiry is
	// resolved live from the directory, so the template cache would serve a
	// stale roster.
	protected.Get("/password-expiry", a.RequireAdmin(), a.handlePasswordExpiryV2)

	// Bulk actions (Phase 3 + 4) — registered BEFORE each /<kind>/* wildcard
	// POST so Fiber matches the exact /<kind>/bulk path first.
	protected.Post("/users/bulk", a.handleBulkUsers)
	protected.Post("/groups/bulk", a.handleBulkGroups)
	protected.Post("/computers/bulk", a.handleBulkComputers)

	// POST routes without caching (these invalidate cache)
	protected.Post("/users/*", a.userModifyHandler)
	protected.Post("/groups/*", a.groupModifyHandler)

	// Pin / unpin (spec §6.5) — CSRF-protected via the `protected` group
	protected.Post("/pin", a.handlePin)
	protected.Post("/unpin", a.handleUnpin)

	protected.Get("/logout", a.logoutHandler)

	f.Use(a.fourOhFourHandler)

	// Log template cache stats periodically
	go a.periodicCacheLogging()
}

// Listen starts the web application server on the specified address.
// It launches the LDAP cache manager in a background goroutine and begins serving HTTP requests.
// The context is used for graceful shutdown signaling to background goroutines.
// This method blocks until the server is shutdown or encounters an error.
func (a *App) Listen(ctx context.Context, addr string) error {
	if a.ldapCache != nil {
		go a.ldapCache.Run(ctx)
	}

	return a.fiber.Listen(addr)
}

// Shutdown gracefully shuts down the application within the given context timeout.
// Order: stop accepting requests → drain in-flight → stop background goroutines → close connections.
func (a *App) Shutdown(ctx context.Context) error {
	log.Info().Msg("Stopping periodic cache logging...")
	close(a.stopCacheLog)

	// Drain in-flight HTTP requests first, before stopping caches they may be reading
	log.Info().Msg("Shutting down Fiber server...")
	shutdownErr := a.fiber.ShutdownWithContext(ctx)
	if shutdownErr != nil {
		log.Error().Err(shutdownErr).Msg("Error shutting down Fiber server")
	}

	// Now safe to stop background goroutines — no handlers are reading from caches
	log.Info().Msg("Stopping template cache...")
	a.templateCache.Stop()

	if a.ldapCache != nil {
		log.Info().Msg("Stopping LDAP cache manager...")
		a.ldapCache.Stop()
	}

	log.Info().Msg("Stopping rate limiter...")
	a.rateLimiter.Stop()

	// Close pinned-store bbolt handle
	if a.pinnedDB != nil {
		log.Info().Msg("Closing pinned store...")
		if err := a.pinnedDB.Close(); err != nil {
			log.Warn().Err(err).Msg("Failed to close pinned store db")
		}
	}

	// Close LDAP connections last
	log.Info().Msg("Closing LDAP connections...")
	if a.ldapReadonly != nil {
		if err := a.ldapReadonly.Close(); err != nil {
			log.Warn().Err(err).Msg("Failed to close LDAP readonly client")
		}
	}

	return shutdownErr
}

// getUserLDAP creates a user-bound LDAP client from session credentials.
// The caller must close the returned client via defer client.Close().
// Returns a fiber.StatusUnauthorized error if session has no credentials,
// which handle500 will convert to a login redirect.
func (a *App) getUserLDAP(c fiber.Ctx) (*ldap.LDAP, error) {
	sess, err := a.sessionStore.Get(c)
	if err != nil {
		return nil, fmt.Errorf("getUserLDAP: session error: %w", err)
	}
	defer sess.Release()

	dn, _ := sess.Get("dn").(string)
	password, _ := sess.Get("password").(string)

	if dn == "" || password == "" {
		return nil, fiber.NewError(fiber.StatusUnauthorized, "session expired or missing credentials")
	}

	client, err := ldap.New(a.ldapConfig, dn, password, a.ldapOpts...)
	if err != nil {
		// LDAP bind failure likely means expired/changed password → redirect to login
		return nil, fiber.NewError(fiber.StatusUnauthorized, "LDAP connection failed, please re-login")
	}

	return client, nil
}

// templateCacheMiddleware creates middleware for template caching
func (a *App) templateCacheMiddleware() fiber.Handler {
	return func(c fiber.Ctx) error {
		// Only cache GET requests
		if c.Method() != fiber.MethodGet {
			return c.Next()
		}

		// Generate cache key
		cacheKey := a.templateCache.generateCacheKey(c)

		// Try to serve from cache
		if cachedContent, found := a.templateCache.Get(cacheKey); found {
			c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)
			c.Set("X-Cache", "HIT")

			return c.Send(cachedContent)
		}

		// Set cache miss header for debugging
		c.Set("X-Cache", "MISS")

		return c.Next()
	}
}

// cacheStatsHandler provides cache statistics for monitoring
func (a *App) cacheStatsHandler(c fiber.Ctx) error {
	stats := a.templateCache.Stats()

	return c.JSON(stats)
}

// poolStatsHandler provides LDAP performance statistics for monitoring
func (a *App) poolStatsHandler(c fiber.Ctx) error {
	if a.ldapReadonly == nil {
		return c.JSON(map[string]any{
			"message": "No service account configured - per-user LDAP credentials in use",
		})
	}

	stats := a.ldapReadonly.GetPoolStats()

	return c.JSON(map[string]any{
		"stats": stats,
	})
}

// periodicCacheLogging logs cache statistics periodically for monitoring
func (a *App) periodicCacheLogging() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			a.templateCache.LogStats()
		case <-a.stopCacheLog:
			return
		}
	}
}

func handle500(c fiber.Ctx, err error) error {
	var fiberErr *fiber.Error
	if errors.As(err, &fiberErr) {
		switch fiberErr.Code {
		case fiber.StatusUnauthorized:
			log.Warn().Err(err).Msg("session expired or invalid, redirecting to login")

			return c.Redirect().To("/login")
		default:
			// Use the fiber error's status code instead of always 500
			c.Status(fiberErr.Code)
		}
	} else {
		c.Status(fiber.StatusInternalServerError)
	}

	log.Error().Err(err).Send()

	c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)

	// Use a generic error to avoid leaking internal details to the user
	displayErr := errors.New("an unexpected error occurred")
	renderErr := templates.FiveHundred(displayErr).
		Render(c.Context(), c.Response().BodyWriter())
	if renderErr != nil {
		// Fallback: plain text to avoid infinite recursion if template render fails
		return c.SendString("Internal Server Error")
	}

	return nil
}

func (a *App) fourOhFourHandler(c fiber.Ctx) error {
	c.Status(fiber.StatusNotFound)
	c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)

	return templates.FourOhFour(c.Path()).Render(c.Context(), c.Response().BodyWriter())
}

// GetCSRFToken extracts the CSRF token from the context
func (a *App) GetCSRFToken(c fiber.Ctx) string {
	return csrf.TokenFromContext(c)
}
