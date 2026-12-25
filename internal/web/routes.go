package web

import (
	"net/http"

	"github.com/pklnx/archivum/internal/oauth"
	"github.com/pklnx/archivum/internal/web/ui"
)

// access says who may call a route. The same table registers the routes,
// authorizes requests and is compared with openapi.yaml in a test, so the
// documented access cannot drift from the enforced one.
type access int

const (
	accessSession access = iota // a session only; the zero value, so a forgotten field is the strictest
	accessLogin                 // the login endpoints: no session needed, refused with a key
	accessPublic                // no login: health checks, UI code, the spec
	accessRead                  // a session or an API key with "read"
	accessSync                  // a session or an API key with "sync"
	// accessMetrics: an admin's session, or an API key with "metrics" (a
	// scope no other key has, alone in its key) whose owner is still an
	// admin and not locked (#397, part 3). Any other user gets 403.
	accessMetrics
	// accessDeviceClient: a native app's own endpoints (the token endpoint
	// and revocation), with the credentials in a form body: no session and
	// no token; the handler never reads the cookie. A bearer token gets
	// 403 (#184).
	accessDeviceClient
	// accessOffline: a device token with "read" whose sign-in was confirmed
	// with the text that names the offline copy (#245). A session, an API
	// key and any other device get 403.
	accessOffline
	// accessAnnotate: an API key or a device with "annotate" (#269). No
	// session, also not an admin's: the web UI has no tags and notes.
	accessAnnotate
)

type route struct {
	pattern string // "GET /api/messages/{sha}"
	handler http.Handler
	access  access
	ui      bool // the UI code: not an API route, not in the spec
	// catchAll answers paths under /api/ that no other route takes; it is
	// not in the spec.
	catchAll bool
	// auditor: an auditor (#393) may call the route. Deny by default: an
	// auditor's request to any other route that needs a login answers 403
	// and writes auditor.denied. openapi.yaml marks the same routes with
	// x-auditor.
	auditor bool
}

// routes lists every route of the server.
func (s *Server) routes() []route {
	h := func(pattern string, f http.HandlerFunc, a access) route {
		return route{pattern: pattern, handler: f, access: a}
	}
	// au is h for a route an auditor may call (the allowlist).
	au := func(pattern string, f http.HandlerFunc, a access) route {
		rt := h(pattern, f, a)
		rt.auditor = true
		return rt
	}
	app := ui.Handler()
	routes := []route{
		h("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok\n"))
		}, accessPublic),
		h("GET /healthz/sync", s.handleSyncHealth, accessPublic),
		h("GET /healthz/jobs", s.handleJobsHealth, accessPublic),
		h("GET "+openAPIPath, s.handleOpenAPI, accessPublic),
		// The API version and the versions served (#184, part 1).
		h("GET /api/version", s.handleAPIVersion, accessPublic),

		au("GET /api/session", s.handleGetSession, accessLogin),
		au("POST /api/session", s.handleLogin, accessLogin),
		au("POST /api/session/2fa", s.handleTwoFactorLogin, accessLogin),
		au("POST "+passkeyLoginBeginPath, s.handleBeginPasskeyLogin, accessLogin),
		au("POST "+passkeyLoginFinishPath, s.handleFinishPasskeyLogin, accessLogin),
		au("DELETE /api/session", s.handleLogout, accessLogin),
		// The first admin from the operator's setup link (#396, part 3).
		au("POST "+setupPath, s.handleSetup, accessLogin),
		// An auditor picks the grant the session reads through (#393).
		au("PUT /api/session/grant", s.handleSelectGrant, accessSession),

		au("PUT "+profilePasswordPath, s.handleChangeOwnPassword, accessSession),
		au("PATCH /api/profile", s.handleUpdateProfile, accessSession),
		au("GET /api/profile/2fa", s.handleGetTwoFactor, accessSession),
		au("POST /api/profile/2fa/setup", s.handleBeginTwoFactor, accessSession),
		au("POST /api/profile/2fa/confirm", s.handleConfirmTwoFactor, accessSession),
		h("DELETE /api/profile/2fa", s.handleDisableTwoFactor, accessSession),
		h("POST /api/profile/2fa/recovery-codes", s.handleRegenerateRecoveryCodes, accessSession),
		au("GET /api/profile/passkeys", s.handleListPasskeys, accessSession),
		au("POST /api/profile/passkeys/begin", s.handleBeginPasskeyRegistration, accessSession),
		au("POST /api/profile/passkeys/finish", s.handleFinishPasskeyRegistration, accessSession),
		au("DELETE /api/profile/passkeys/{id}", s.handleRemovePasskey, accessSession),
		h("GET /api/profile/api-keys", s.handleListAPIKeys, accessSession),
		h("POST /api/profile/api-keys", s.handleCreateAPIKey, accessSession),
		// Device sign-in (#184, part 2a). The confirm routes are not on
		// the auditor allowlist: auditors cannot sign in devices. The
		// app's own routes take no session, like the login routes, so an
		// auditor's session cannot reach a gate there; the store refuses
		// an auditor's code.
		h("POST /api/device/authorize/preview", s.handleDeviceAuthorizePreview, accessSession),
		h("POST /api/device/authorize/passkey", s.handleDeviceAuthorizePasskey, accessSession),
		h("POST /api/device/authorize", s.handleDeviceAuthorize, accessSession),
		au("POST "+deviceTokenPath, s.handleDeviceToken, accessDeviceClient),
		au("POST "+deviceRevokePath, s.handleDeviceRevoke, accessDeviceClient),
		// The own devices (#184, part 2b): not for auditors, who have none.
		h("GET /api/profile/devices", s.handleListOwnDevices, accessSession),
		h("DELETE /api/profile/devices/{id}", s.handleRevokeOwnDevice, accessSession),
		h("DELETE /api/profile/api-keys/{id}", s.handleRevokeOwnAPIKey, accessSession),
		// The admin's address for alert mail (#397, part 5): admins only,
		// 403 for anyone else before any lookup.
		h("GET /api/profile/notifications", s.handleGetNotifications, accessSession),
		h("PUT /api/profile/notifications", s.handleSetNotifications, accessSession),
		h("POST /api/profile/notifications/confirm", s.handleConfirmNotifications, accessSession),
		h("DELETE /api/profile/notifications", s.handleRemoveNotifications, accessSession),
		h("DELETE /api/profile/notifications/pending", s.handleCancelNotifications, accessSession),

		h("GET /api/users", s.handleListUsers, accessSession),
		h("POST /api/users", s.handleCreateUser, accessSession),
		h("PATCH /api/users/{name}", s.handleUpdateUser, accessSession),
		h("DELETE /api/users/{name}", s.handleDeleteUser, accessSession),
		h("POST /api/users/{name}/password", s.handleResetUserPassword, accessSession),
		h("POST /api/users/{name}/2fa/reset", s.handleResetUserTwoFactor, accessSession),
		h("DELETE /api/users/{name}/passkeys", s.handleRemoveUserPasskeys, accessSession),
		h("POST /api/users/{name}/separate-storage", s.handleSeparateUserStorage, accessSession),
		// The accounts a user owns with their content encryption state
		// (pklnx/archivum#118): admins only, with a session.
		h("GET /api/users/{name}/accounts", s.handleListUserAccounts, accessSession),
		// A user's devices (#184, part 2b): admins only, with a session,
		// 403 before any lookup; not for the own user (the profile).
		h("GET /api/users/{name}/devices", s.handleListUserDevices, accessSession),
		h("DELETE /api/users/{name}/devices", s.handleRevokeUserDevices, accessSession),
		h("DELETE /api/users/{name}/devices/{id}", s.handleRevokeUserDevice, accessSession),
		// Customer groups (#470): admins only, with a session.
		h("GET /api/groups", s.handleListGroups, accessSession),
		h("POST /api/groups", s.handleCreateGroup, accessSession),
		h("PATCH /api/groups/{id}", s.handleUpdateGroup, accessSession),
		h("DELETE /api/groups/{id}", s.handleDeleteGroup, accessSession),
		h("GET /api/api-keys", s.handleListAllAPIKeys, accessSession),
		h("DELETE /api/api-keys/{id}", s.handleRevokeAnyAPIKey, accessSession),

		h("GET /api/retention/rules", s.handleListRetentionRules, accessSession),
		h("POST /api/retention/rules", s.handleCreateRetentionRule, accessSession),
		h("DELETE /api/retention/rules/{id}", s.handleDeleteRetentionRule, accessSession),
		h("GET /api/legal-holds", s.handleListLegalHolds, accessSession),
		h("POST /api/legal-holds", s.handleCreateLegalHold, accessSession),
		h("POST /api/legal-holds/{id}/release", s.handleReleaseLegalHold, accessSession),
		h("GET /api/retention/runs", s.handleListDeletionRuns, accessSession),
		h("POST /api/retention/runs", s.handleCreateDeletionRun, accessSession),
		h("GET /api/retention/runs/{id}", s.handleGetDeletionRun, accessSession),
		h("POST /api/retention/runs/{id}/confirm", s.handleConfirmDeletionRun, accessSession),
		h("POST /api/retention/runs/{id}/cancel", s.handleCancelDeletionRun, accessSession),

		// Auditor grants (#393): owners manage their own with a session, no
		// API key, as for shares; auditors list theirs; admins revoke any.
		au("GET /api/auditor-grants", s.handleListGrants, accessSession),
		h("POST /api/auditor-grants", s.handleCreateGrant, accessSession),
		h("GET /api/auditor-grants/{id}", s.handleGetGrant, accessSession),
		h("PATCH /api/auditor-grants/{id}", s.handleExtendGrant, accessSession),
		h("DELETE /api/auditor-grants/{id}", s.handleRevokeGrant, accessSession),

		// Users see their own entries, admins everyone's.
		au("GET /api/audit", s.handleAudit, accessSession),

		au("GET /api/status", s.handleStatus, accessRead),
		// Storage usage (#397, part 4): admins see everything, members the
		// size of their own accounts and whether new mail is archived.
		h("GET /api/usage", s.handleUsage, accessSession),
		h("POST /api/usage/refresh", s.handleRefreshUsage, accessSession),
		// Instance metrics in Prometheus text: IDs and counts, no names.
		h("GET /api/metrics", s.handleMetrics, accessMetrics),
		au("GET /api/accounts", s.handleAccounts, accessRead),
		h("POST /api/accounts", s.handleCreateAccount, accessSession),
		h("PATCH /api/accounts/{name}", s.handleUpdateAccount, accessSession),
		h("DELETE /api/accounts/{name}", s.handleDeleteAccount, accessSession),
		// Content encryption (#22): the owner and admins switch on, only
		// the owner switches off, with the step-up; a session only.
		h("PUT /api/accounts/{name}/encryption", s.handleSetAccountEncryption, accessSession),
		h("GET /api/accounts/{name}/purge", s.handlePurgePreview, accessSession),
		h("POST /api/accounts/{name}/purge", s.handleConfirmPurge, accessSession),
		// It logs in to the IMAP server: account setup, not reading.
		h("GET /api/accounts/{name}/server-folders", s.handleServerFolders, accessSession),
		h("POST /api/accounts/{name}/sync", s.handleSyncAccount, accessSync),
		h("POST /api/accounts/{name}/fills", s.handleStartFill, accessSession),
		h("POST /api/accounts/{name}/fills/folders", s.handleFillFolders, accessSession),
		h("PATCH /api/accounts/{name}/fills/{id}", s.handleChangeFill, accessSession),
		h("POST /api/accounts/{name}/fills/{id}/resume", s.handleResumeFill, accessSession),
		h("POST /api/accounts/{name}/fills/{id}/cancel", s.handleCancelFill, accessSession),
		// SMTP credentials of smtp accounts (#395): the owner, who is an
		// admin, with a session; any admin lists and revokes them all.
		h("GET /api/accounts/{name}/smtp-credentials", s.handleListSMTPCredentials, accessSession),
		h("POST /api/accounts/{name}/smtp-credentials", s.handleCreateSMTPCredential, accessSession),
		h("DELETE /api/accounts/{name}/smtp-credentials/{id}", s.handleRevokeSMTPCredential, accessSession),
		h("GET /api/admin/smtp-credentials", s.handleListAllSMTPCredentials, accessSession),
		h("DELETE /api/admin/smtp-credentials/{id}", s.handleRevokeAnySMTPCredential, accessSession),
		// Only the owner shares, within their group, with a session (#389, #470).
		h("PUT /api/accounts/{name}/shares/{user}", s.handleShareAccount, accessSession),
		h("DELETE /api/accounts/{name}/shares/{user}", s.handleUnshareAccount, accessSession),
		// Access by address (#128): only the owner gives and changes it,
		// the owner or an admin removes it, admins list a user's; with a
		// session.
		h("POST /api/accounts/{name}/address-access", s.handleAddAddressAccess, accessSession),
		h("PATCH /api/address-access/{id}", s.handleChangeAddressAccess, accessSession),
		h("DELETE /api/address-access/{id}", s.handleRemoveAddressAccess, accessSession),
		h("GET /api/users/{name}/address-access", s.handleListUserAddressAccess, accessSession),
		h("POST /api/sync", s.handleSyncAll, accessSync),
		// Signing in with Microsoft or Google (pklnx/archivum#3): the
		// caller's own accounts, with a session.
		h("POST "+oauthFlowsPath, s.handleBeginOAuthFlow, accessSession),
		h("POST "+oauthFlowFinishPath, s.handleFinishOAuthFlow, accessSession),

		au("GET /api/messages", s.handleListMessages, accessRead),
		au("GET /api/messages/{sha}", s.handleMessage, accessRead),
		au("GET /api/messages/{sha}/conversation", s.handleConversation, accessRead),
		au("GET /api/messages/{sha}/html", s.handleMessageHTML, accessRead),
		au("GET /api/messages/{sha}/raw", s.handleMessageRaw, accessRead),
		au("GET /api/messages/{sha}/parts/{n}", s.handleMessagePart, accessRead),

		// The offline copy of a device (#245, offline.go, offline_bulk.go).
		h("GET /api/offline/accounts", s.handleOfflineAccounts, accessOffline),
		h("GET /api/offline/changes", s.handleOfflineChanges, accessOffline),
		h("GET /api/offline/accounts/{id}/locations", s.handleOfflineLocations, accessOffline),
		h("POST /api/offline/content", s.handleOfflineContent, accessOffline),
		h("POST /api/offline/raw", s.handleOfflineRaw, accessOffline),

		// The user's own tags and notes (#269, annotations.go).
		h("GET /api/annotations", s.handleAnnotations, accessAnnotate),
		h("POST /api/annotations", s.handleChangeAnnotations, accessAnnotate),

		// Unknown paths and methods under /api/ answer JSON 404 (after the
		// login), not the mux's text.
		{pattern: "/api/", handler: http.HandlerFunc(s.handleUnknownAPI), access: accessSession, catchAll: true, auditor: true},

		{pattern: "GET /{$}", handler: app, access: accessPublic, ui: true},
		// Where the providers send the browser back after a sign-in: the
		// page, like "/". It does nothing on the server; the page sends
		// code and state with POST /api/oauth/flows/finish.
		{pattern: "GET " + oauth.CallbackPath, handler: app, access: accessPublic, ui: true},
		// The confirm page of a device sign-in (#184, part 3): the page,
		// like "/". It takes the app's request out of the address and
		// checks it with POST /api/device/authorize/preview.
		{pattern: "GET " + deviceAuthorizePath, handler: app, access: accessPublic, ui: true},
		{pattern: "GET /assets/", handler: app, access: accessPublic, ui: true},
	}
	// The web app manifest and its icons, at fixed names in the root.
	for _, path := range ui.RootPaths() {
		routes = append(routes, route{pattern: "GET " + path, handler: app, access: accessPublic, ui: true})
	}
	return routes
}
