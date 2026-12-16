package web

import (
	"context"
	"fmt"
	"github.com/ddletotam/ddmailserver/internal/directory"
	"io/fs"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/ddletotam/ddmailserver/internal/authlimit"
	caldavserver "github.com/ddletotam/ddmailserver/internal/caldav/server"
	carddavserver "github.com/ddletotam/ddmailserver/internal/carddav/server"
	"github.com/ddletotam/ddmailserver/internal/clientip"
	"github.com/ddletotam/ddmailserver/internal/config"
	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/notify"
	"github.com/ddletotam/ddmailserver/internal/oauth"
	"github.com/ddletotam/ddmailserver/internal/push"
	"github.com/ddletotam/ddmailserver/internal/search"
	msgsvc "github.com/ddletotam/ddmailserver/internal/service/messages"
	"github.com/gorilla/mux"
)

// Server represents the web server
type Server struct {
	// outboundIPs: extra source IPs of outgoing mail, for users' SPF.
	outboundIPs []string
	database    *db.DB
	// bot — служебное API бота регистрации (bot_api.go); nil — выключено.
	bot *botAPI
	// lunlun — связка с lunlun.io (lunlun_link.go); nil — выключена.
	lunlun *lunlunLink
	// messages owns message mutations (flags, delete, purge) and the
	// upstream sync they imply — shared with the IMAP server.
	messages        *msgsvc.Service
	jwtSecret       string
	router          *mux.Router
	addr            string
	server          *http.Server
	i18n            *I18n        // default i18n (for backward compatibility)
	i18nManager     *I18nManager // manages all locales
	authRateLimiter *RateLimiter
	// clientIP decides which forwarding headers to believe. Defaults to
	// trusting loopback only; see SetClientIPResolver.
	clientIP *clientip.Resolver
	// authLimiter throttles failed logins (shared with IMAP/SMTP/DAV);
	// nil disables throttling. See SetAuthLimiter.
	authLimiter *authlimit.Limiter
	// senders overrides database for sender-ownership lookups (tests).
	senders         db.SenderStore
	oauthConfig     *config.OAuthConfig
	googleOAuth     *oauth.GoogleOAuth
	microsoftOAuth  *oauth.MicrosoftOAuth
	caldavServer    *caldavserver.Server
	carddavServer   *carddavserver.Server
	searchIndexer   *search.Indexer
	notifyHub       *notify.Hub
	syncIntervalSec int
	// triggerOutbox asks the scheduler to send queued mail immediately instead
	// of waiting for its next tick. Optional; see SetOutboxTrigger.
	triggerOutbox func()
	// triggerCycle asks the scheduler for one scheduling pass now. Optional;
	// see SetCycleTrigger.
	triggerCycle func()

	// publicEndpoints is what device profiles tell clients to connect to —
	// the internet-facing hostname and ports, which are not the ports this
	// process listens on. See SetPublicEndpoints.
	publicEndpoints config.PublicEndpoints

	// push — доставка push о новой почте (nil — выключена); pushTokens
	// подменяет database для токенов устройств (тесты). См. SetPush.
	push       *push.Dispatcher
	pushTokens PushTokenStore

	// lookupTXT resolves TXT records for domain verification; nil means the
	// system resolver (tests substitute a fake).
	lookupTXT func(ctx context.Context, name string) ([]string, error)

	// registrationDisabled turns off self-service sign-up (POST /api/register
	// and the tab on the login page). See SetRegistrationEnabled.
	registrationDisabled bool
	// directory: organizations' AD/LDAP (internal/directory); nil — none.
	directory *directory.Service

	// adminNetworks: /admin and /api/admin only from these networks (empty — any).
	adminNetworks []*net.IPNet
}

// New creates a new web server
func New(database *db.DB, jwtSecret string, host string, port int, locale string, oauthConfig *config.OAuthConfig) *Server {
	addr := fmt.Sprintf("%s:%d", host, port)

	// Initialize i18n manager with all locales
	i18nManager := NewI18nManager()

	// Default locale for backward compatibility
	if locale == "" {
		locale = "en"
	}

	s := &Server{
		clientIP:        clientip.Default(),
		database:        database,
		messages:        msgsvc.NewWithDB(database),
		jwtSecret:       jwtSecret,
		router:          mux.NewRouter(),
		addr:            addr,
		i18n:            i18nManager.Get(locale), // default i18n
		i18nManager:     i18nManager,
		authRateLimiter: NewRateLimiter(5, time.Minute), // 5 attempts per minute
		oauthConfig:     oauthConfig,
		caldavServer:    caldavserver.New(database, "/caldav/"),
		carddavServer:   carddavserver.New(database, "/carddav/"),
	}

	// Initialize Google OAuth - check config.yaml first, then database
	if oauthConfig != nil && oauthConfig.IsGoogleOAuthConfigured() {
		s.googleOAuth = oauth.NewGoogleOAuth(&oauthConfig.Google)
		log.Printf("Google OAuth configured from config file with redirect URI: %s", oauthConfig.Google.RedirectURI)
	} else {
		// Try to load from database
		s.initGoogleOAuthFromDB()
	}

	// Initialize Microsoft OAuth - check config.yaml first, then database
	if oauthConfig != nil && oauthConfig.IsMicrosoftOAuthConfigured() {
		s.microsoftOAuth = oauth.NewMicrosoftOAuth(&oauthConfig.Microsoft)
		log.Printf("Microsoft OAuth configured from config file with redirect URI: %s", oauthConfig.Microsoft.RedirectURI)
	} else {
		// Try to load from database
		s.initMicrosoftOAuthFromDB()
	}

	s.setupRoutes()

	s.server = &http.Server{
		Addr:    addr,
		Handler: s.router,
	}

	log.Printf("Web server created, will listen on %s (default locale: %s)", addr, locale)

	return s
}

// setupRoutes configures all HTTP routes
func (s *Server) setupRoutes() {
	// Apply global middleware
	s.router.Use(s.LoggingMiddleware)
	s.router.Use(s.BodyLimitMiddleware)
	s.router.Use(s.CORSMiddleware)
	s.router.Use(s.SessionMiddleware)

	// Serve static files
	staticFiles, _ := fs.Sub(staticFS, "static")
	s.router.PathPrefix("/static/").Handler(http.StripPrefix("/static/", http.FileServer(http.FS(staticFiles))))

	// Public web routes
	s.router.HandleFunc("/", s.HandleIndex).Methods("GET")
	s.router.HandleFunc("/login", s.HandleLoginPage).Methods("GET")
	s.router.HandleFunc("/logout", s.HandleLogout).Methods("GET")
	s.router.HandleFunc("/forgot-password", s.HandleForgotPasswordPage).Methods("GET")
	// Public: after a moderated sign-up there is no session yet, and the
	// recovery key (one-time cookie) must still be shown.
	s.router.HandleFunc("/recovery-key", s.HandleShowRecoveryKeyPage).Methods("GET")
	s.router.HandleFunc("/invite/{token}", s.HandleInvitePage).Methods("GET")

	// Public API routes
	s.router.HandleFunc("/health", s.HandleHealthCheck).Methods("GET")

	// Telegram sign-up bot service API — before the generic /api subrouters.
	s.registerBotRoutes()
	s.registerLunlunRoutes()
	s.registerListRoutes()

	// Auth routes with rate limiting (5 attempts per minute per IP)
	authRouter := s.router.PathPrefix("/api").Subrouter()
	authRouter.Use(s.RateLimitMiddleware(s.authRateLimiter))
	authRouter.HandleFunc("/register", s.HandleRegister).Methods("POST")
	authRouter.HandleFunc("/invite/{token}", s.HandleInviteRegister).Methods("POST")
	authRouter.HandleFunc("/login", s.HandleLogin).Methods("POST")
	authRouter.HandleFunc("/forgot-password", s.HandleForgotPassword).Methods("POST")

	// OAuth routes (requires auth - user must be logged in to add accounts)
	// Always register routes - they check if OAuth is configured internally
	oauthRouter := s.router.PathPrefix("/oauth").Subrouter()
	oauthRouter.Use(s.WebAuthMiddleware)
	oauthRouter.HandleFunc("/google/start", s.HandleGoogleOAuthStart).Methods("GET")
	oauthRouter.HandleFunc("/google/callback", s.HandleGoogleOAuthCallback).Methods("GET")
	oauthRouter.HandleFunc("/google/calendar/start", s.HandleGoogleCalendarOAuthStart).Methods("GET")
	oauthRouter.HandleFunc("/google/calendar/callback", s.HandleGoogleCalendarOAuthCallback).Methods("GET")
	oauthRouter.HandleFunc("/google/contacts/start", s.HandleGoogleContactsOAuthStart).Methods("GET")
	oauthRouter.HandleFunc("/google/contacts/callback", s.HandleGoogleContactsOAuthCallback).Methods("GET")
	oauthRouter.HandleFunc("/microsoft/start", s.HandleMicrosoftOAuthStart).Methods("GET")
	oauthRouter.HandleFunc("/microsoft/callback", s.HandleMicrosoftOAuthCallback).Methods("GET")

	// Settings API (uses session cookie auth, must be registered before general API routes)
	settingsAPI := s.router.PathPrefix("/api/settings").Subrouter()
	settingsAPI.Use(s.APIAuthMiddleware) // Returns JSON error instead of redirect
	settingsAPI.HandleFunc("/password", s.HandleChangePassword).Methods("POST")
	settingsAPI.HandleFunc("/language", s.HandleChangeLanguage).Methods("POST")
	settingsAPI.HandleFunc("/account", s.HandleDeleteUserAccount).Methods("DELETE")
	settingsAPI.HandleFunc("/card/{id}/photo", s.HandleOwnStaffPhoto).Methods("GET")
	settingsAPI.HandleFunc("/card/{id}/photo", s.HandleSetOwnStaffPhoto).Methods("POST", "DELETE")
	settingsAPI.HandleFunc("/oauth/google", s.HandleSaveGoogleOAuthSettings).Methods("POST")
	settingsAPI.HandleFunc("/oauth/microsoft", s.HandleSaveMicrosoftOAuthSettings).Methods("POST")

	// Application passwords: protocol-only credentials, one per device. The
	// secret is returned by the create call and never again — see
	// migrations/047.
	settingsAPI.HandleFunc("/app-passwords", s.HandleListAppPasswords).Methods("GET")
	settingsAPI.HandleFunc("/app-passwords", s.HandleCreateAppPassword).Methods("POST")
	settingsAPI.HandleFunc("/app-passwords/{id}", s.HandleRevokeAppPassword).Methods("DELETE")

	// Device configuration profile. GET rather than POST because iOS installs
	// a .mobileconfig from a plain link; it mints a credential as a side
	// effect, which is why it lives behind the authenticated subrouter.
	settingsAPI.HandleFunc("/mobileconfig", s.HandleExportMobileconfig).Methods("GET")

	// Import is two calls on purpose: preview reports what the profile would
	// do and whether it collides with an existing account, import applies it
	// once the user has answered. Nothing is written until the second call.
	settingsAPI.HandleFunc("/mobileconfig/preview", s.HandlePreviewMobileconfig).Methods("POST")
	settingsAPI.HandleFunc("/mobileconfig/import", s.HandleImportMobileconfig).Methods("POST")

	// Admin API (admin-only). Registered before general /api subrouter so the
	// more-specific prefix wins in gorilla/mux's first-match-wins traversal.
	adminAPI := s.router.PathPrefix("/api/admin").Subrouter()
	adminAPI.Use(s.APIAdminMiddleware)
	// Только администратор сервера: пользователи, регистрация, лимиты,
	// приглашения, администраторы сервера, организации.
	srv := s.serverAdminOnly
	adminAPI.HandleFunc("/users/{id}/ban", srv(s.HandleAdminToggleBan)).Methods("POST")
	adminAPI.HandleFunc("/users/{id}/approve", srv(s.HandleAdminApproveUser)).Methods("POST")
	adminAPI.HandleFunc("/settings/registration", srv(s.HandleAdminSetRegistrationMode)).Methods("POST")
	adminAPI.HandleFunc("/settings/limits", srv(s.HandleAdminSetLimits)).Methods("POST")
	adminAPI.HandleFunc("/invites", srv(s.HandleAdminCreateInvite)).Methods("POST")
	adminAPI.HandleFunc("/admins", srv(s.HandleAdminCreateAdmin)).Methods("POST")
	adminAPI.HandleFunc("/organizations", srv(s.HandleAdminCreateOrganization)).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/rename", srv(s.HandleAdminRenameOrganization)).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}", srv(s.HandleAdminDeleteOrganization)).Methods("DELETE")
	adminAPI.HandleFunc("/domains/{id}/organization", srv(s.HandleAdminSetDomainOrganization)).Methods("POST")
	adminAPI.HandleFunc("/admins/{id}", srv(s.HandleAdminDeleteAdmin)).Methods("DELETE")
	adminAPI.HandleFunc("/invites/{id}", srv(s.HandleAdminRevokeInvite)).Methods("DELETE")
	adminAPI.HandleFunc("/users/{id}", srv(s.HandleAdminDeleteUser)).Methods("DELETE")
	// Администратор сервера — всё; администратор организации — только своё
	// (проверка в обработчиках).
	adminAPI.HandleFunc("/organizations/{org}/directory", s.HandleAdminSaveDirectory).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/directory", s.HandleAdminDeleteDirectory).Methods("DELETE")
	adminAPI.HandleFunc("/organizations/{org}/directory/test", s.HandleAdminTestDirectory).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/directory/sync", s.HandleAdminSyncDirectory).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/staff", s.HandleAdminCreateResource).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/staff/{id}", s.HandleAdminSaveStaffCard).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/staff/{id}/photo", s.HandleAdminStaffPhoto).Methods("GET")
	adminAPI.HandleFunc("/organizations/{org}/staff/{id}/photo", s.HandleAdminSetStaffPhoto).Methods("POST", "DELETE")
	adminAPI.HandleFunc("/organizations/{org}/show-mobile", s.HandleAdminSetShowMobile).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/admins", s.HandleAdminCreateOrgAdmin).Methods("POST")
	adminAPI.HandleFunc("/organizations/{org}/admins/{id}", s.HandleAdminDeleteOrgAdmin).Methods("DELETE")
	adminAPI.HandleFunc("/domains", s.HandleAdminCreateDomain).Methods("POST")
	adminAPI.HandleFunc("/domains/{id}/verify", s.HandleAdminVerifyDomain).Methods("POST")
	adminAPI.HandleFunc("/domains/{id}/toggle", s.HandleAdminToggleDomain).Methods("POST")
	adminAPI.HandleFunc("/domains/{id}", s.HandleAdminDeleteDomain).Methods("DELETE")
	adminAPI.HandleFunc("/mailboxes", s.HandleAdminCreateMailbox).Methods("POST")
	adminAPI.HandleFunc("/mailboxes/{id}/password", s.HandleAdminMailboxPassword).Methods("POST")
	adminAPI.HandleFunc("/mailboxes/{id}/toggle", s.HandleAdminToggleMailbox).Methods("POST")
	adminAPI.HandleFunc("/mailboxes/{id}", s.HandleAdminDeleteMailbox).Methods("DELETE")

	// Accounts API (uses session cookie auth, must be registered before general API routes)
	accountsAPI := s.router.PathPrefix("/api/accounts").Subrouter()
	accountsAPI.Use(s.APIAuthMiddleware) // Returns JSON error instead of redirect
	accountsAPI.HandleFunc("", s.HandleGetAccounts).Methods("GET")
	accountsAPI.HandleFunc("", s.HandleCreateAccount).Methods("POST")
	accountsAPI.HandleFunc("/{id}", s.HandleGetAccount).Methods("GET")
	accountsAPI.HandleFunc("/{id}", s.HandleUpdateAccount).Methods("PUT")
	accountsAPI.HandleFunc("/{id}", s.HandleDeleteAccount).Methods("DELETE")

	// Protected API routes (uses JWT token auth)
	api := s.router.PathPrefix("/api").Subrouter()
	api.Use(s.AuthMiddleware)

	// DDMail desktop client auto-detection
	s.router.HandleFunc("/.well-known/ddmail", s.HandleDDMailDiscovery).Methods("GET")

	// Desktop client API (Bearer token auth)
	desktopAPI := s.router.PathPrefix("/api/desktop/v1").Subrouter()
	desktopAPI.HandleFunc("/auth/login", s.HandleDesktopLogin).Methods("POST")
	desktopAPI.HandleFunc("/auth/refresh", s.HandleDesktopRefresh).Methods("POST")
	desktopAPI.HandleFunc("/ws", s.HandleDesktopWebSocket).Methods("GET")
	// All other desktop endpoints require auth
	desktopAuthAPI := desktopAPI.PathPrefix("").Subrouter()
	desktopAuthAPI.Use(s.DesktopAuthMiddleware)
	desktopAuthAPI.HandleFunc("/folders", s.HandleDesktopFolders).Methods("GET")
	desktopAuthAPI.HandleFunc("/conversations", s.HandleDesktopConversations).Methods("GET")
	desktopAuthAPI.HandleFunc("/conversations/messages", s.HandleDesktopConversationMessages).Methods("POST")
	desktopAuthAPI.HandleFunc("/search", s.HandleDesktopSearch).Methods("GET")
	desktopAuthAPI.HandleFunc("/messages/{id}/source", s.HandleDesktopMessageSource).Methods("GET")
	desktopAuthAPI.HandleFunc("/messages/{id}/parts/{cid}", s.HandleDesktopMessagePart).Methods("GET")
	desktopAuthAPI.HandleFunc("/messages/{id}/attachments/{index}", s.HandleDesktopAttachment).Methods("GET")
	desktopAuthAPI.HandleFunc("/messages/flags", s.HandleDesktopSetFlags).Methods("POST")
	desktopAuthAPI.HandleFunc("/messages/delete", s.HandleDesktopDeleteMessages).Methods("POST")
	desktopAuthAPI.HandleFunc("/changes", s.HandleDesktopChanges).Methods("GET")
	desktopAuthAPI.HandleFunc("/spam/mark-domain", s.HandleDesktopMarkSpamByDomain).Methods("POST")
	desktopAuthAPI.HandleFunc("/spam/blacklist-and-purge", s.HandleDesktopBlacklistAndPurge).Methods("POST")
	desktopAuthAPI.HandleFunc("/spam/restore", s.HandleDesktopSpamRestore).Methods("POST")
	desktopAuthAPI.HandleFunc("/identities", s.HandleDesktopIdentities).Methods("GET")
	desktopAuthAPI.HandleFunc("/dialog-folders", s.HandleDesktopDialogFolders).Methods("GET")
	desktopAuthAPI.HandleFunc("/dialog-folders", s.HandleDesktopDialogFoldersSave).Methods("PUT")
	desktopAuthAPI.HandleFunc("/identity-groups", s.HandleDesktopIdentityGroups).Methods("GET")
	desktopAuthAPI.HandleFunc("/identity-groups", s.HandleDesktopIdentityGroupsSave).Methods("PUT")
	desktopAuthAPI.HandleFunc("/send", s.HandleDesktopSend).Methods("POST")
	desktopAuthAPI.HandleFunc("/calendars", s.organizerAPI(s.HandleDesktopCalendars)).Methods("GET")
	desktopAuthAPI.HandleFunc("/calendar-events", s.organizerAPI(s.HandleDesktopCalendarEvents)).Methods("GET")
	// Tasks (VTODO) are their own endpoint, not a flavour of calendar-events:
	// they have no end, often no start, and would have nowhere to sit on a
	// week grid. See handlers_desktop_tasks.go.
	desktopAuthAPI.HandleFunc("/tasks", s.organizerAPI(s.HandleDesktopTasks)).Methods("GET")
	// Completion is its own call, not a field on the event PATCH: that handler
	// is shaped around recurrence scope and start/end, which a task has no use
	// for.
	desktopAuthAPI.HandleFunc("/tasks/{id}/completion", s.organizerAPI(s.HandleDesktopTaskCompletion)).Methods("POST")
	// Создание, правка и удаление задач — как у событий: правка уходит во
	// внешний CalDAV-источник через очередь обратной синхронизации.
	desktopAuthAPI.HandleFunc("/tasks", s.organizerAPI(s.HandleDesktopTaskCreate)).Methods("POST")
	desktopAuthAPI.HandleFunc("/tasks/{id}", s.organizerAPI(s.HandleDesktopTaskPatch)).Methods("PATCH")
	desktopAuthAPI.HandleFunc("/tasks/{id}", s.organizerAPI(s.HandleDesktopTaskDelete)).Methods("DELETE")
	desktopAuthAPI.HandleFunc("/events/{id}/rsvp", s.organizerAPI(s.HandleDesktopEventRSVP)).Methods("POST")
	desktopAuthAPI.HandleFunc("/events/{id}", s.organizerAPI(s.HandleDesktopEventPatch)).Methods("PATCH")
	desktopAuthAPI.HandleFunc("/events/{id}", s.organizerAPI(s.HandleDesktopEventDelete)).Methods("DELETE")
	desktopAuthAPI.HandleFunc("/events", s.organizerAPI(s.HandleDesktopEventCreate)).Methods("POST")
	desktopAuthAPI.HandleFunc("/avatars", s.HandleDesktopAvatar).Methods("GET")
	desktopAuthAPI.HandleFunc("/address-books", s.organizerAPI(s.HandleDesktopAddressBooks)).Methods("GET")
	desktopAuthAPI.HandleFunc("/contacts/search", s.HandleDesktopContactSearch).Methods("GET")
	desktopAuthAPI.HandleFunc("/contacts", s.organizerAPI(s.HandleDesktopContacts)).Methods("GET")
	desktopAuthAPI.HandleFunc("/contacts", s.organizerAPI(s.HandleDesktopContactCreate)).Methods("POST")
	desktopAuthAPI.HandleFunc("/contacts/{id}", s.organizerAPI(s.HandleDesktopContactPatch)).Methods("PATCH")
	desktopAuthAPI.HandleFunc("/contacts/{id}", s.organizerAPI(s.HandleDesktopContactDelete)).Methods("DELETE")
	// Устройства для push (APNs, HMS, FCM) — одна регистрация на все платформы.
	desktopAuthAPI.HandleFunc("/push/token", s.HandleDesktopPushTokenRegister).Methods("POST")
	desktopAuthAPI.HandleFunc("/push/token", s.HandleDesktopPushTokenDelete).Methods("DELETE")

	// CalDAV server (uses Basic Auth, handles its own authentication)
	// MUST be registered BEFORE the catch-all "/" web routes
	s.router.HandleFunc("/.well-known/caldav", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" || r.Method == "OPTIONS" {
			// For WebDAV methods, rewrite path and handle directly (avoid redirect which iOS may not follow properly)
			r.URL.Path = "/caldav/"
			s.caldavServer.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, "/caldav/", http.StatusMovedPermanently)
	})
	s.router.PathPrefix("/caldav/").Handler(s.caldavServer)

	// CardDAV server (uses Basic Auth, handles its own authentication)
	s.router.HandleFunc("/.well-known/carddav", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" || r.Method == "OPTIONS" {
			r.URL.Path = "/carddav/"
			s.carddavServer.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, "/carddav/", http.StatusMovedPermanently)
	})
	s.router.PathPrefix("/carddav/").Handler(s.carddavServer)

	// Protected web routes
	web := s.router.PathPrefix("/").Subrouter()
	web.Use(s.WebAuthMiddleware)

	// Dashboard
	web.HandleFunc("/dashboard", s.HandleDashboard).Methods("GET")

	// Recovery key display (after registration)

	// The user's own domains and mailboxes (docs/lunlun-bot-plan.md)
	web.HandleFunc("/domains", s.HandleMyDomainsPage).Methods("GET")
	web.HandleFunc("/billing", s.HandleMyBillingPage).Methods("GET")
	web.HandleFunc("/sso/lunlun", s.HandleSSOToLunlun).Methods("GET")
	web.HandleFunc("/sso/issue", s.HandleSSOIssue).Methods("GET")
	web.HandleFunc("/domains/add", s.HandleMyAddDomain).Methods("POST")
	web.HandleFunc("/domains/{id:[0-9]+}/verify", s.HandleMyVerifyDomain).Methods("POST")
	web.HandleFunc("/domains/{id:[0-9]+}/delete", s.HandleMyDeleteDomain).Methods("POST")
	web.HandleFunc("/mailboxes/add", s.HandleMyAddMailbox).Methods("POST")
	web.HandleFunc("/mailboxes/{id:[0-9]+}/password", s.HandleMyMailboxPassword).Methods("POST")
	web.HandleFunc("/mailboxes/{id:[0-9]+}/delete", s.HandleMyDeleteMailbox).Methods("POST")
	web.HandleFunc("/notices/{id:[0-9]+}/dismiss", s.HandleDismissNotice).Methods("POST")
	web.HandleFunc("/lists", s.HandleMyListsPage).Methods("GET")
	web.HandleFunc("/lists/add", s.HandleMyAddList).Methods("POST")
	web.HandleFunc("/lists/{id:[0-9]+}/delete", s.HandleMyDeleteList).Methods("POST")
	web.HandleFunc("/lists/{id:[0-9]+}/tier", s.HandleMyListTier).Methods("POST")
	web.HandleFunc("/lists/{id:[0-9]+}/subscribers/{sid:[0-9]+}/delete", s.HandleMyRemoveSubscriber).Methods("POST")

	// Accounts web pages
	web.HandleFunc("/accounts", s.HandleAccountsPage).Methods("GET")
	web.HandleFunc("/accounts/list", s.HandleAccountsList).Methods("GET")
	web.HandleFunc("/accounts/new", s.HandleAccountFormPage).Methods("GET")
	web.HandleFunc("/accounts/save", s.HandleSaveAccount).Methods("POST")
	web.HandleFunc("/accounts/{id}/edit", s.HandleAccountFormPage).Methods("GET")
	web.HandleFunc("/accounts/{id}/logs", s.HandleAccountLogsPage).Methods("GET")
	web.HandleFunc("/accounts/{id}/sync", s.HandleSyncAccountWeb).Methods("POST")
	web.HandleFunc("/accounts/{id}/toggle", s.HandleToggleAccountWeb).Methods("POST")
	web.HandleFunc("/accounts/{id}", s.HandleDeleteAccountWeb).Methods("DELETE")

	// Inbox & messages

	// Attachments

	// Compose

	// Settings
	web.HandleFunc("/settings", s.HandleSettingsPage).Methods("GET")

	// Admin (server settings + user management). WebAdminMiddleware checks the
	// is_admin flag and 404s for non-admins, so the page is invisible to the
	// rest. The catch-all `web` subrouter has WebAuthMiddleware globally; that
	// runs first, then the admin gate.
	web.Handle("/admin", s.WebAdminMiddleware(http.HandlerFunc(s.HandleAdminPage))).Methods("GET")
	web.Handle("/admin/users", s.WebAdminMiddleware(s.serverAdminOnly(s.HandleAdminListUsers))).Methods("GET")
	web.Handle("/admin/domains", s.WebAdminMiddleware(http.HandlerFunc(s.HandleAdminDomainsPage))).Methods("GET")
	web.Handle("/admin/organizations", s.WebAdminMiddleware(s.serverAdminOnly(s.HandleAdminOrganizationsPage))).Methods("GET")
	web.Handle("/admin/organizations/{org}/directory", s.WebAdminMiddleware(http.HandlerFunc(s.HandleAdminDirectoryPage))).Methods("GET")
	web.Handle("/admin/organizations/{org}/staff", s.WebAdminMiddleware(http.HandlerFunc(s.HandleAdminStaffPage))).Methods("GET")
	web.Handle("/admin/organizations/{org}/staff/{id}", s.WebAdminMiddleware(http.HandlerFunc(s.HandleAdminStaffCardPage))).Methods("GET")

	// Domains (for MX server)

	// Calendars web pages
	web.HandleFunc("/calendars", s.organizerPage(s.HandleCalendarsPage)).Methods("GET")
	web.HandleFunc("/calendars/sources/list", s.organizerAPI(s.HandleCalendarSourcesList)).Methods("GET")
	web.HandleFunc("/calendars/list", s.organizerAPI(s.HandleCalendarsList)).Methods("GET")
	web.HandleFunc("/calendars/sources/create", s.organizerAPI(s.HandleCreateCalendarSourceWeb)).Methods("POST")
	web.HandleFunc("/calendars/sources/create-ics-url", s.organizerAPI(s.HandleCreateICSURLSource)).Methods("POST")
	web.HandleFunc("/calendars/create", s.organizerAPI(s.HandleCreateLocalCalendar)).Methods("POST")
	web.HandleFunc("/calendars/sources/{id}/sync", s.organizerAPI(s.HandleSyncCalendarSource)).Methods("POST")
	web.HandleFunc("/calendars/sources/{id}/update", s.organizerAPI(s.HandleUpdateCalendarSourceWeb)).Methods("POST")
	web.HandleFunc("/calendars/sources/{id}", s.organizerAPI(s.HandleDeleteCalendarSourceWeb)).Methods("DELETE")
	web.HandleFunc("/calendars/{id}/enabled", s.organizerAPI(s.HandleToggleCalendarEnabled)).Methods("POST")
	web.HandleFunc("/calendars/{id}", s.organizerAPI(s.HandleDeleteCalendarWeb)).Methods("DELETE")
	web.HandleFunc("/calendars/import", s.organizerAPI(s.HandleImportICSWeb)).Methods("POST")

	// Contacts web pages
	web.HandleFunc("/contacts", s.organizerPage(s.HandleContactsPage)).Methods("GET")
	web.HandleFunc("/contacts/sources/list", s.organizerAPI(s.HandleContactSourcesList)).Methods("GET")
	web.HandleFunc("/contacts/addressbooks/list", s.organizerAPI(s.HandleAddressBooksList)).Methods("GET")
	web.HandleFunc("/contacts/sources/create", s.organizerAPI(s.HandleCreateContactSourceWeb)).Methods("POST")
	web.HandleFunc("/contacts/addressbooks/create", s.organizerAPI(s.HandleCreateLocalAddressBook)).Methods("POST")
	web.HandleFunc("/contacts/sources/{id}/update", s.organizerAPI(s.HandleUpdateContactSourceWeb)).Methods("POST")
	web.HandleFunc("/contacts/sources/{id}/sync", s.organizerAPI(s.HandleSyncContactSource)).Methods("POST")
	web.HandleFunc("/contacts/sources/{id}", s.organizerAPI(s.HandleDeleteContactSourceWeb)).Methods("DELETE")
	web.HandleFunc("/contacts/addressbooks/{id}", s.organizerAPI(s.HandleDeleteAddressBookWeb)).Methods("DELETE")

	// Vault (soft-deleted messages)

	// Spam section
	web.HandleFunc("/spam/rules", s.HandleSpamRulesPage).Methods("GET")
	web.HandleFunc("/spam/rules", s.HandleCreateSpamRule).Methods("POST")
	web.HandleFunc("/spam/rules/{id}", s.HandleDeleteSpamRule).Methods("DELETE")
	web.HandleFunc("/spam/settings", s.HandleSpamSettingsPage).Methods("GET")
	web.HandleFunc("/spam/settings/{name}", s.HandleToggleSpamCheck).Methods("POST")
	web.HandleFunc("/spam/settings/weight/{name}", s.HandleSetSpamCheckWeight).Methods("POST")

	// Search

	// Domains API

	// Mailboxes API

	// Calendar Sources API
	calSourcesAPI := s.router.PathPrefix("/api/calendar-sources").Subrouter()
	calSourcesAPI.Use(s.APIAuthMiddleware)
	calSourcesAPI.HandleFunc("", s.HandleGetCalendarSources).Methods("GET")
	calSourcesAPI.HandleFunc("", s.HandleCreateCalendarSource).Methods("POST")
	calSourcesAPI.HandleFunc("/{id}", s.HandleGetCalendarSource).Methods("GET")
	calSourcesAPI.HandleFunc("/{id}", s.HandleUpdateCalendarSource).Methods("PUT")
	calSourcesAPI.HandleFunc("/{id}", s.HandleDeleteCalendarSource).Methods("DELETE")

	// Calendars API
	calendarsAPI := s.router.PathPrefix("/api/calendars").Subrouter()
	calendarsAPI.Use(s.APIAuthMiddleware)
	calendarsAPI.HandleFunc("", s.HandleGetCalendars).Methods("GET")
	calendarsAPI.HandleFunc("/{id}", s.HandleGetCalendar).Methods("GET")
	calendarsAPI.HandleFunc("/{id}", s.HandleUpdateCalendar).Methods("PUT")
	calendarsAPI.HandleFunc("/{id}", s.HandleDeleteCalendar).Methods("DELETE")
	calendarsAPI.HandleFunc("/{id}/events", s.HandleGetEvents).Methods("GET")
	calendarsAPI.HandleFunc("/{id}/events", s.HandleCreateEvent).Methods("POST")
	calendarsAPI.HandleFunc("/{id}/events/with-attendees", s.HandleCreateEventWithAttendees).Methods("POST")
	calendarsAPI.HandleFunc("/{id}/import", s.HandleImportICS).Methods("POST")

	// Events API
	eventsAPI := s.router.PathPrefix("/api/events").Subrouter()
	eventsAPI.Use(s.APIAuthMiddleware)
	eventsAPI.HandleFunc("/{id}", s.HandleGetEvent).Methods("GET")
	eventsAPI.HandleFunc("/{id}", s.HandleUpdateEvent).Methods("PUT")
	eventsAPI.HandleFunc("/{id}", s.HandleDeleteEvent).Methods("DELETE")
	eventsAPI.HandleFunc("/{id}/attendees", s.HandleGetEventAttendees).Methods("GET")
	eventsAPI.HandleFunc("/{id}/attendees", s.HandleUpdateEventAttendees).Methods("PUT")
	eventsAPI.HandleFunc("/{id}/respond", s.HandleRespondToInvite).Methods("POST")
	eventsAPI.HandleFunc("/{id}/send-invites", s.HandleSendInvites).Methods("POST")
	eventsAPI.HandleFunc("/{id}/cancel", s.HandleCancelEvent).Methods("POST")

	log.Printf("Routes configured")
}

// Start starts the web server
func (s *Server) Start() error {
	log.Printf("Starting web server on %s", s.addr)

	if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}

	return nil
}

// SetSearchIndexer sets the Meilisearch indexer for full-text search
func (s *Server) SetSearchIndexer(indexer *search.Indexer) {
	s.searchIndexer = indexer
}

// SetNotifyHub sets the notification hub for WebSocket push events.
func (s *Server) SetNotifyHub(hub *notify.Hub) {
	s.notifyHub = hub
}

// SetOutboxTrigger wires the scheduler's «send queued mail now» hook.
//
// Queueing a message is not sending it: without this the row waited for the
// periodic cycle, so every send was delayed by up to one interval. Optional —
// nil just means the message goes out on the next tick, as before.
func (s *Server) SetOutboxTrigger(trigger func()) {
	s.triggerOutbox = trigger
}

// SetCycleTrigger wires the scheduler's «run a pass now» hook.
//
// Editing an account or a source lifts its login pause (the provider rejected
// the old credentials, see package authfail); with this the new credentials
// are tried within seconds instead of at the next tick. Optional.
func (s *Server) SetCycleTrigger(trigger func()) {
	s.triggerCycle = trigger
}

// credentialsChanged is called after the user saved an account or source:
// the DB layer has already lifted its login pause; run the sync pass now.
func (s *Server) credentialsChanged() {
	if s.triggerCycle != nil {
		s.triggerCycle()
	}
}

// kickOutbox asks the scheduler to send queued mail now, if a trigger is wired.
func (s *Server) kickOutbox() {
	if s.triggerOutbox != nil {
		s.triggerOutbox()
	}
}

// SetSyncIntervalSec sets the sync interval for display in the UI
func (s *Server) SetSyncIntervalSec(sec int) {
	s.syncIntervalSec = sec
}

// SetClientIPResolver sets which proxies' forwarding headers are believed
// when determining the client address and the requested host.
func (s *Server) SetClientIPResolver(r *clientip.Resolver) {
	if r != nil {
		s.clientIP = r
	}
	s.wireDAVAuth()
}

// senderIdentityStore returns where sender ownership is looked up.
func (s *Server) senderIdentityStore() db.SenderStore {
	if s.senders != nil {
		return s.senders
	}
	return s.database
}

// SetAuthLimiter enables failed-login throttling for the web, desktop,
// CalDAV and CardDAV logins.
func (s *Server) SetAuthLimiter(l *authlimit.Limiter) {
	s.authLimiter = l
	s.wireDAVAuth()
}

// wireDAVAuth hands the limiter and client-IP resolver to the embedded DAV
// servers; called from both setters so their order does not matter.
func (s *Server) wireDAVAuth() {
	s.caldavServer.SetAuthLimiter(s.authLimiter, s.clientIP)
	s.carddavServer.SetAuthLimiter(s.authLimiter, s.clientIP)
}

// SetPublicEndpoints wires the internet-facing hostname and ports used when
// generating device configuration profiles.
//
// These are deliberately separate from the listen ports: this deployment binds
// 10993/10465 and lets the firewall redirect 993/465 onto them, so a profile
// built from the listen configuration would hand phones a port that answers
// only from inside the host.
func (s *Server) SetPublicEndpoints(p config.PublicEndpoints) {
	s.publicEndpoints = p
}

// SetRegistrationEnabled turns self-service registration on (the default) or
// off; with it off only an administrator creates accounts.
// SetAdminNetworks limits the admin pages and API to these IPs/CIDRs; empty
// allows any address. Invalid entries are reported and skipped.
func (s *Server) SetAdminNetworks(entries []string) error {
	nets, err := parseNetworks(entries)
	s.adminNetworks = nets
	return err
}

func (s *Server) SetRegistrationEnabled(enabled bool) {
	s.registrationDisabled = !enabled
}

// Stop stops the web server
func (s *Server) Stop() error {
	log.Printf("Stopping web server")
	s.authRateLimiter.Stop()
	return s.server.Close()
}

// initGoogleOAuthFromDB loads Google OAuth settings from database
func (s *Server) initGoogleOAuthFromDB() {
	settings, err := s.database.GetGoogleOAuthSettings()
	if err != nil {
		log.Printf("Failed to load Google OAuth settings from DB: %v", err)
		return
	}

	if settings.ClientID == "" || settings.ClientSecret == "" {
		return
	}

	s.googleOAuth = oauth.NewGoogleOAuth(&config.GoogleOAuthConfig{
		ClientID:     settings.ClientID,
		ClientSecret: settings.ClientSecret,
		RedirectURI:  settings.RedirectURI,
	})
	log.Printf("Google OAuth configured from database with redirect URI: %s", settings.RedirectURI)
}

// initMicrosoftOAuthFromDB loads Microsoft OAuth settings from database
func (s *Server) initMicrosoftOAuthFromDB() {
	settings, err := s.database.GetMicrosoftOAuthSettings()
	if err != nil {
		log.Printf("Failed to load Microsoft OAuth settings from DB: %v", err)
		return
	}

	if settings.ClientID == "" || settings.ClientSecret == "" {
		return
	}

	s.microsoftOAuth = oauth.NewMicrosoftOAuth(&config.MicrosoftOAuthConfig{
		ClientID:     settings.ClientID,
		ClientSecret: settings.ClientSecret,
		RedirectURI:  settings.RedirectURI,
	})
	log.Printf("Microsoft OAuth configured from database with redirect URI: %s", settings.RedirectURI)
}
