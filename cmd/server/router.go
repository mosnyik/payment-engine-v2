package main

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/platform/config"
	"github.com/sirfi/payment-engine-v2/internal/platform/gateway"
	"github.com/sirfi/payment-engine-v2/internal/platform/ratelimit"
	"github.com/sirfi/payment-engine-v2/internal/tenant"
)

// publicRouteIPLimit bounds the handful of fully public, unauthenticated
// entry points (admin/portal login, portal register/verify) per client IP
// per minute — brute-force/enumeration protection where there's no
// tenant/tier to key on yet (see gateway.HMACMiddleware's own per-tier
// limiting for every route after auth). Deliberately conservative: a real
// user only calls these a handful of times a minute; this is anti-abuse,
// not a throughput budget.
const publicRouteIPLimit = 20

// publicRateLimit bounds GET /rate/{fiatCurrency} per client IP per minute.
// Generous relative to how often the answer can actually change:
// rate.CurrentRateJob only recomputes current_rates every
// RATE_CURRENT_RATE_INTERVAL (default 15m), so no legitimate caller gains
// anything by polling faster than that — this limit exists to cap
// scraping/abuse, not to throttle real usage.
const publicRateLimit = 60

// publicWebhookIPLimit bounds the settlement/treasury provider-webhook
// routes per client IP per minute. Higher than the other public limits
// deliberately: unlike a login/register endpoint, real traffic here comes
// from a small, fixed set of known provider IPs, not diverse end-users, so
// per-IP limiting is a good fit — and a dropped webhook is costly (a
// provider may not retry, turning into a missed settlement/deposit
// confirmation that needs manual ops intervention), so this leaves real
// headroom for a legitimate burst of confirmations.
const publicWebhookIPLimit = 120

// buildRouter wires every module built so far into one router. Separated
// from main() so tests can exercise the real HTTP surface directly via
// httptest, without needing a running process. Stores are built once by
// buildStores and shared with main()'s background jobs — see appStores'
// doc comment for why that sharing matters.
func buildRouter(cfg *config.Config, stores *appStores) (chi.Router, error) {
	// stores.tenant satisfies gateway.CredentialLookup — proven at compile
	// time in internal/tenant/tenant.go, used here for real.
	r, protected := gateway.NewRouter(stores.tenant, cfg.HMACClockSkew, stores.audit, stores.ratelimit, cfg.IsProduction())
	publicLimit := ratelimit.IPMiddleware(stores.ratelimit, publicRouteIPLimit, "public-auth")
	rateLimit := ratelimit.IPMiddleware(stores.ratelimit, publicRateLimit, "public-rate")
	webhookLimit := ratelimit.IPMiddleware(stores.ratelimit, publicWebhookIPLimit, "public-webhook")

	// A minimal authenticated smoke-test route proving an issued credential
	// actually works end to end, not just that Store-level HMAC logic is
	// correct in isolation.
	protected.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		tenantID, _ := gateway.TenantIDFromContext(r.Context())
		writeJSON(w, http.StatusOK, map[string]string{"tenant_id": tenantID.String()})
	})

	sh := &sessionHandlers{session: stores.session}
	protected.With(gateway.RequirePermission(gateway.PermissionSessionsWrite)).Post("/sessions", sh.createSession)
	protected.With(gateway.RequirePermission(gateway.PermissionSessionsRead)).Get("/sessions/{sessionID}", sh.getSession)

	// Tenant payout: for a session whose crypto the tenant collected, what
	// it owes (the recipient's payout, our share) and its report of it.
	tph := &tenantPayoutHandlers{settlement: stores.settlement}
	protected.With(gateway.RequirePermission(gateway.PermissionSessionsRead)).Get("/sessions/{sessionID}/payout", tph.get)
	protected.With(gateway.RequirePermission(gateway.PermissionSessionsWrite)).Post("/sessions/{sessionID}/payout", tph.report)

	// KYC as a service. Explicit permission only: an unscoped key doesn't
	// get it, since every call is billed by the provider.
	kh := &kycHandlers{kyc: stores.kyc}
	protected.With(gateway.RequireExplicitPermission(gateway.PermissionKYCVerify)).Post("/kyc/verify", kh.verify)

	// Bank account lookup (Nuban). Explicit permission only, same reason.
	bkh := &bankHandlers{bank: stores.bank}
	protected.With(gateway.RequireExplicitPermission(gateway.PermissionBanksResolve)).Post("/banks/resolve", bkh.resolve)

	h := &adminHandlers{tenant: stores.tenant, compliance: stores.compliance, admin: stores.admin, session: stores.session, sandboxMode: cfg.SandboxMode}
	bh := &adminBrowseHandlers{tenant: stores.tenant, corridor: stores.corridor, session: stores.session, admin: stores.admin, requestAudit: stores.audit}
	sth := &settlementHandlers{settlement: stores.settlement}
	th := &treasuryHandlers{treasury: stores.treasury}
	mch := &merchantCollectionHandlers{treasury: stores.treasury}
	hdw := &hdWalletHandlers{treasury: stores.treasury, admin: stores.admin}
	nh := &notificationHandlers{notification: stores.notification}
	lh := &ledgerHandlers{ledger: stores.ledger}
	rh := &rateHandlers{rate: stores.rate, corridor: stores.corridor}
	ch := &corridorAdminHandlers{corridor: stores.corridor, settlement: stores.settlement, treasury: stores.treasury, compliance: stores.compliance, admin: stores.admin}
	ph := &portalHandlers{
		tenant:       stores.tenant,
		compliance:   stores.compliance,
		corridor:     stores.corridor,
		session:      stores.session,
		settlement:   stores.settlement,
		notification: stores.notification,
		ledger:       stores.ledger,
		sandboxMode:  cfg.SandboxMode,
		kybProvider:  portalKYBProvider(cfg.SandboxMode, cfg.Youverify.Enabled),
	}

	r.With(publicLimit).Post("/admin/login", h.login)

	// Phase 13: admin SSO/OIDC login, only wired up when configured (see
	// buildStores) — an unconfigured deployment sees no new routes at all,
	// password login above is unaffected either way.
	if stores.adminOIDC != nil {
		oh := &adminOIDCHandlers{oidc: stores.adminOIDC, admin: stores.admin, secureCookies: cfg.IsProduction()}
		r.With(publicLimit).Get("/admin/login/oidc", oh.login)
		r.With(publicLimit).Get("/admin/login/oidc/callback", oh.callback)
	}

	// Tenant self-service: passwordless (email magic link), same
	// unauthenticated tier as /admin/login for the three entry points.
	// IP-rate-limited (publicLimit) — the first fully public, unauthenticated
	// routes this codebase has (Phase 9a), so the only anti-abuse layer
	// pre-auth is by client IP, not tenant/tier.
	r.With(publicLimit).Post("/portal/register", ph.register)
	r.With(publicLimit).Post("/portal/login", ph.login)
	r.With(publicLimit).Get("/portal/verify", ph.verify)

	r.Route("/portal", func(portal chi.Router) {
		portal.Use(tenant.PortalMiddleware(stores.tenant))

		portal.Get("/me", ph.me)
		portal.Post("/logout", ph.logout)
		portal.Post("/logout-all", ph.logoutAll)
		portal.Post("/delete-account", ph.deleteAccount)
		portal.Post("/kyb", ph.submitKYB)
		portal.Get("/kyb", ph.getKYB)
		portal.Get("/sessions", ph.listSessions)
		portal.Get("/sessions/{sessionID}", ph.getSession)
		portal.Get("/settlements", ph.listSettlements)
		portal.Get("/balance", ph.getBalance)
		portal.Get("/notifications", ph.listNotifications)
		portal.Post("/api-keys", ph.issueAPIKey)
		portal.Get("/api-keys", ph.listAPIKeys)
		portal.Post("/api-keys/{keyID}/revoke", ph.revokeAPIKey)
		portal.Put("/webhook", ph.setWebhookURL)
		portal.Get("/corridors", ph.listCorridors)
		portal.Post("/corridors/{corridorID}", ph.setCorridorEntitlement)
	})

	// Public, unauthenticated — same tier as /admin/login, deliberately not
	// behind the tenant gateway's HMAC (see rate_handlers.go's doc comment).
	// IP-rate-limited (rateLimit) — see publicRateLimit's doc comment.
	r.With(rateLimit).Get("/rate/{fiatCurrency}", rh.getRate)

	// Self-verified via settlement.VerifyWebhookSignature, not the tenant
	// gateway's HMAC or adminauth — same unauthenticated tier as
	// /admin/login, since a settlement provider is neither a tenant nor an
	// admin. IP-rate-limited (webhookLimit) — see publicWebhookIPLimit's
	// doc comment on why this one is set higher than the other public
	// limits.
	r.With(webhookLimit).Post("/webhooks/settlement/{providerName}", sth.handleWebhook)

	// Telegram manual-payout buttons — same unauthenticated tier, verified
	// against the setWebhook secret_token plus the configured ops chat ID.
	r.With(webhookLimit).Post("/webhooks/telegram", sth.handleTelegramWebhook)

	// Merchants' WhatsApp replies to settlement instructions (forwarded to
	// Telegram) — same unauthenticated tier, verified with Meta's
	// X-Hub-Signature-256; the GET is Meta's one-time URL check.
	r.With(webhookLimit).Get("/webhooks/whatsapp", sth.verifyWhatsAppWebhook)
	r.With(webhookLimit).Post("/webhooks/whatsapp", sth.handleWhatsAppWebhook)

	// Same unauthenticated, self-verified tier as the settlement webhook
	// above — self-custody deposit detection already runs via watcher
	// polling (treasury/watcher.go), so this is only Busha's partner-
	// custodied callback path today, hence the static "busha" segment
	// rather than settlement's {providerName}.
	r.With(webhookLimit).Post("/webhooks/treasury/busha", th.handleDepositWebhook)

	r.Route("/admin", func(admin chi.Router) {
		admin.Use(adminauth.Middleware(stores.admin))

		admin.Post("/tenants", h.createTenant)
		admin.Post("/tenants/{tenantID}/restore", h.restoreTenant)
		admin.Get("/compliance/holds", h.listHolds)
		admin.Post("/compliance/holds/{caseID}/resolve", h.resolveHold)
		admin.Post("/tenants/{tenantID}/api-keys", h.issueAPIKey)
		admin.Post("/tenants/{tenantID}/corridors/{corridorID}", h.setCorridorEntitlement)
		admin.Get("/providers", ch.listProviders)
		admin.Get("/payout-currencies", ch.listPayoutCurrencies)

		// Supported crypto catalog (networks, assets) — what corridors may use.
		cc := &cryptoCatalogHandlers{corridor: stores.corridor, admin: stores.admin}
		admin.Get("/crypto", cc.catalog)
		admin.Get("/crypto/networks", cc.listNetworks)
		admin.Post("/crypto/networks", cc.createNetwork)
		admin.Get("/crypto/networks/{code}", cc.getNetwork)
		admin.Patch("/crypto/networks/{code}", cc.updateNetwork)
		admin.Delete("/crypto/networks/{code}", cc.deleteNetwork)
		admin.Get("/crypto/assets", cc.listAssets)
		admin.Post("/crypto/assets", cc.createAsset)
		admin.Get("/crypto/assets/{code}", cc.getAsset)
		admin.Patch("/crypto/assets/{code}", cc.updateAsset)
		admin.Delete("/crypto/assets/{code}", cc.deleteAsset)

		// Per-currency rate settings: spread and Quidax failure alert emails.
		rsh := &rateSettingsHandlers{rate: stores.rate, admin: stores.admin}
		admin.Get("/rates/settings", rsh.list)
		admin.Get("/rates/{fiat}/settings", rsh.get)
		admin.Patch("/rates/{fiat}/settings", rsh.update)

		admin.Post("/corridors", ch.createCorridor)
		admin.Patch("/corridors/{corridorID}", ch.updateCorridor)
		admin.Delete("/corridors/{corridorID}", ch.deleteCorridor)
		admin.Put("/corridors/{corridorID}/providers", ch.replaceProviders)
		admin.Post("/tenants/{tenantID}/webhook", h.setWebhookURL)
		admin.Post("/sessions/{sessionID}/resolve", h.resolveSessionHold)
		admin.Post("/sessions/{sessionID}/deposit-review", h.resolveDepositReview)
		admin.Get("/settlements", sth.listSettlements)
		admin.Post("/settlements/{settlementID}/retry", sth.retrySettlement)
		admin.Post("/settlements/{settlementID}/complete", sth.completeSettlement)
		admin.Get("/tenants/{tenantID}/merchant-collection", mch.get)
		admin.Put("/tenants/{tenantID}/merchant-collection", mch.update)
		admin.Get("/hd-wallet", hdw.platform)
		admin.Get("/tenants/{tenantID}/hd-parent", hdw.getParent)
		admin.Put("/tenants/{tenantID}/hd-parent", hdw.setParent)
		admin.Delete("/tenants/{tenantID}/hd-parent", hdw.clearParent)
		admin.Post("/settlements/reversals/{reversalID}/resolve", sth.resolveReversal)
		admin.Get("/notifications/deliveries", nh.listDeliveries)
		admin.Post("/notifications/deliveries/{deliveryID}/retry", nh.retryDelivery)
		admin.Get("/ledger/discrepancies", lh.listDiscrepancies)
		admin.Post("/ledger/discrepancies/{discrepancyID}/resolve", lh.resolveDiscrepancy)

		// Phase 11: admin read/browse surface — the GET-only counterpart to
		// every act-on-one-record route above, needed before a frontend
		// dashboard can be built against this API. See
		// docs/IMPLEMENTATION_PLAN.md's Phase 11 section.
		admin.Get("/tenants", bh.listTenants)
		admin.Get("/tenants/{tenantID}", bh.getTenant)
		admin.Get("/corridors", bh.listCorridors)
		admin.Get("/corridors/{corridorID}", bh.getCorridor)
		admin.Get("/tenants/{tenantID}/sessions", bh.listTenantSessions)
		admin.Get("/sessions/{sessionID}", bh.getSession)
		admin.Get("/audit-log", bh.listAuditLog)
		admin.Get("/request-audit-log", bh.listRequestAuditLog)
	})

	// Every route above lives under /v2 — the whole app is versioned at
	// this single mount point rather than per-route.
	versioned := chi.NewRouter()
	// Wired before Mount so it runs first, ahead of every auth middleware
	// (HMAC, admin, portal) — see methodNotAllowedMiddleware's doc comment
	// for why that ordering matters, not just where it's convenient.
	versioned.Use(methodNotAllowedMiddleware(versioned))
	versioned.Mount("/v2", r)

	// Dev/staging-only: browse docs/openapi.yaml at /docs. Unversioned
	// (it's tooling, not an API endpoint) and skipped in production since
	// it reads the spec straight off disk rather than embedding it.
	if !cfg.IsProduction() {
		d := docsHandlers{}
		versioned.Get("/docs", d.ui)
		versioned.Get("/docs/openapi.yaml", d.spec)
	}

	return versioned, nil
}

// httpMethods is every verb this app registers routes under — used to probe
// "does this path exist for some *other* method" below.
var httpMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// methodNotAllowedMiddleware answers a wrong-method request to a real,
// registered path with a proper 405 (Allow header + JSON body matching
// writeErr's shape everywhere else in this API) instead of letting it fall
// through.
//
// Falling through is the actual bug this fixes: gateway.NewRouter mounts
// its HMAC-protected sub-router at "/" (protecting every tenant-gateway
// route not otherwise made public), and chi middleware runs for *any*
// request that lands on a mounted router regardless of whether that
// request's path/method combo matches anything inside it. So today, e.g. a
// GET to the POST-only /v2/portal/register never reaches chi's own routing
// logic at all — HMACMiddleware fires first, finds no signature headers,
// and returns a misleading 401 ("missing signature headers") instead of an
// honest 405. Every admin/portal sub-route has the identical issue via
// adminauth.Middleware/tenant.PortalMiddleware. Router.Match performs the
// same tree walk as real routing but never invokes a handler or middleware,
// so it's unaffected by any of that — this runs as the very first
// middleware on the top-level router, ahead of every auth layer, precisely
// so it decides "wrong method" before any of them get a chance to
// misreport it as "wrong credentials".
func methodNotAllowedMiddleware(router chi.Router) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if router.Match(chi.NewRouteContext(), r.Method, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}

			var allowed []string
			for _, method := range httpMethods {
				if method == r.Method {
					continue
				}
				if router.Match(chi.NewRouteContext(), method, r.URL.Path) {
					allowed = append(allowed, method)
				}
			}
			if len(allowed) == 0 {
				// Doesn't exist for any method either — an honest 404, not
				// this middleware's job to report.
				next.ServeHTTP(w, r)
				return
			}

			w.Header().Set("Allow", strings.Join(allowed, ", "))
			writeErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s not allowed on %s", r.Method, r.URL.Path))
		})
	}
}
