package main

import (
	"context"
	"crypto"
	"errors"
	"flag"
	"fmt"
	"github.com/ddletotam/ddmailserver/internal/directory"
	"github.com/ddletotam/ddmailserver/internal/maillink"
	"log"
	"net"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/ddletotam/ddmailserver/internal/authlimit"
	"github.com/ddletotam/ddmailserver/internal/caldav/importer"
	"github.com/ddletotam/ddmailserver/internal/carddav/vcardedit"
	"github.com/ddletotam/ddmailserver/internal/clientip"
	"github.com/ddletotam/ddmailserver/internal/config"
	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/dkimsign"
	"github.com/ddletotam/ddmailserver/internal/feedtrim"
	imapclient "github.com/ddletotam/ddmailserver/internal/imap/client"
	imapserver "github.com/ddletotam/ddmailserver/internal/imap/server"
	"github.com/ddletotam/ddmailserver/internal/notify"
	"github.com/ddletotam/ddmailserver/internal/oauth"
	"github.com/ddletotam/ddmailserver/internal/parser"
	"github.com/ddletotam/ddmailserver/internal/push"
	"github.com/ddletotam/ddmailserver/internal/search"
	smtpmx "github.com/ddletotam/ddmailserver/internal/smtp/mx"
	smtpserver "github.com/ddletotam/ddmailserver/internal/smtp/server"
	"github.com/ddletotam/ddmailserver/internal/web"
	"github.com/ddletotam/ddmailserver/internal/worker"
	"github.com/ddletotam/ddmailserver/migrations"
	"github.com/emersion/go-message"
)

// migrateSchema applies (or, for -migrate=plan, prints) the embedded schema
// migrations. With -migrate=off it only warns about pending ones.
func migrateSchema(database *db.DB, mode string) error {
	ctx := context.Background()
	switch mode {
	case "plan":
		plan, err := database.PlanMigrations(ctx, migrations.FS())
		if err != nil {
			return err
		}
		fmt.Print(plan.String())
		return nil
	case "off":
		plan, err := database.PlanMigrations(ctx, migrations.FS())
		if err != nil {
			log.Printf("Warning: -migrate=off and the schema state is unclear: %v", err)
			return nil
		}
		if len(plan.Pending) > 0 {
			log.Printf("Warning: -migrate=off with %d pending migration(s), first %s",
				len(plan.Pending), plan.Pending[0].File)
		}
		return nil
	default:
		return database.RunMigrations(ctx, migrations.FS())
	}
}

const banner = `
╔══════════════════════════════════════════╗
║     MailServer - Email Aggregator        ║
║     Self-hosted IMAP/SMTP Proxy          ║
╚══════════════════════════════════════════╝
`

func main() {
	// Register charset reader for non-UTF8 email encodings
	message.CharsetReader = imapclient.CharsetReader

	// Parse command line flags
	configPath := flag.String("config", "configs/config.yaml", "Path to configuration file")
	migrateMode := flag.String("migrate", "auto",
		"Schema migrations: auto (apply pending, then serve), plan (print what would be applied and exit), "+
			"only (apply pending and exit), off (do not touch the schema)")
	createAdmin := flag.String("create-admin", "",
		"Create an administrator account with this login and exit. The password is read from stdin "+
			"(one line); an empty line generates one and prints it")
	flag.Parse()

	switch *migrateMode {
	case "auto", "plan", "only", "off":
	default:
		log.Fatalf("Invalid -migrate=%q: want auto, plan, only or off", *migrateMode)
	}

	fmt.Print(banner)

	// Load configuration
	log.Printf("Loading configuration from %s", *configPath)
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		log.Fatalf("Invalid configuration: %v", err)
	}

	log.Printf("Configuration loaded successfully")

	// Which proxies' X-Forwarded-* headers to believe (default: loopback).
	clientIPResolver, err := clientip.New(cfg.Security.TrustedProxies)
	if err != nil {
		log.Fatalf("Invalid security.trusted_proxies: %v", err)
	}

	// One limiter for every protocol, so guesses spread over IMAP, SMTP,
	// DAV and the web all count against the same IP and username.
	authLimiter, err := authlimit.New(cfg.Security.AuthLimit)
	if err != nil {
		log.Fatalf("Failed to create auth limiter: %v", err)
	}

	// Connect to database
	log.Printf("Connecting to database at %s:%d", cfg.Database.Host, cfg.Database.Port)
	database, err := db.Connect(cfg.Database.GetDSN())
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	// Closed explicitly at the end of shutdown — see shutdown().
	log.Printf("Database connection established")

	if err := migrateSchema(database, *migrateMode); err != nil {
		log.Fatalf("Startup aborted: %v", err)
	}
	if *migrateMode == "plan" || *migrateMode == "only" {
		return
	}
	if *createAdmin != "" {
		if err := createAdminAccount(database, *createAdmin, os.Stdin, os.Stdout); err != nil {
			log.Fatalf("create-admin: %v", err)
		}
		return
	}

	// Set encryption key for password encryption/decryption
	database.SetEncryptionKey(cfg.Security.EncryptionKey)

	// Migrate any unencrypted passwords
	log.Printf("Checking for unencrypted passwords...")
	if err := database.MigrateUnencryptedPasswords(); err != nil {
		log.Fatalf("Failed to migrate unencrypted passwords: %v", err)
	}

	// One-off backfill: decode RFC 2047 encoded-words in message headers
	// that were stored before the decoder landed. Runs every startup
	// because new lenient-decoder fixes might catch more rows; the query
	// only touches rows that still contain `=?...?=` markers, so an
	// already-clean DB completes in milliseconds.
	go func() {
		n, err := database.BackfillEncodedHeaders(parser.DecodeMIMEHeader)
		if err != nil {
			log.Printf("BackfillEncodedHeaders: %v", err)
			return
		}
		if n > 0 {
			log.Printf("BackfillEncodedHeaders: decoded %d messages", n)
		}
	}()

	// Адреса и телефоны контактов сверх трёх, отброшенные до миграции 057:
	// перечитываются из vcard_data. Дёшево на каждом старте (трогает только
	// строки, где карточка расходится с колонками).
	go func() {
		n, err := database.BackfillContactValues(func(data string) ([]string, []string, error) {
			f, err := vcardedit.Read(data)
			return f.Emails, f.Phones, err
		})
		if err != nil {
			log.Printf("BackfillContactValues: %v", err)
			return
		}
		if n > 0 {
			log.Printf("BackfillContactValues: restored all emails/phones of %d contacts", n)
		}
	}()

	// One-off: backfill ATTENDEE/ORGANIZER rows on calendar events whose
	// ical_data was synced before the structured-attendee write-paths landed.
	// Cheap on every subsequent boot (idempotent, no-op when DB is current).
	if err := importer.BackfillAttendees(database); err != nil {
		log.Printf("Warning: attendee backfill failed: %v", err)
	}

	// Feed versions of messages (without quoted history and signature) are
	// computed in the background from message_feed_queue, filled by a trigger
	// on messages — every write path is covered without calling anything.
	feedCtx, stopFeed := context.WithCancel(context.Background())
	defer stopFeed()
	go feedtrim.NewWorker(database).Run(feedCtx)

	// Initialize Meilisearch if configured. The indexer runs in the
	// background: it waits for Meilisearch, then drains search_index_queue
	// (filled by a trigger on messages) so new, changed and deleted messages
	// reach the index within seconds, whichever path wrote them.
	searchCtx, stopSearch := context.WithCancel(context.Background())
	defer stopSearch()
	var searchIndexer *search.Indexer
	if cfg.Meilisearch.Host != "" && cfg.Meilisearch.APIKey != "" {
		log.Printf("Initializing Meilisearch at %s...", cfg.Meilisearch.Host)
		searchClient := search.New(&cfg.Meilisearch)
		searchIndexer = search.NewIndexer(searchClient, database)
		go searchIndexer.Run(searchCtx)
	} else {
		log.Printf("Meilisearch not configured, search will use database")
		// Nobody drains the queue; don't let it collect every change. A
		// later-configured Meilisearch starts empty and gets a full reindex.
		if err := database.ClearSearchIndexQueue(); err != nil {
			log.Printf("Warning: %v", err)
		}
	}

	// Initialize worker pool
	log.Printf("Initializing worker pool...")
	for _, key := range cfg.Workers.DeprecatedKeys() {
		log.Printf("WARNING: config key %s is obsolete and ignored — size the pool with workers.imap_workers / workers.smtp_workers", key)
	}
	workersCfg := cfg.Workers.WithDefaults()
	pool := worker.NewPool(workersCfg.IMAPWorkers, workersCfg.SMTPWorkers, workersCfg.QueueSize)
	pool.Start()

	// Resolve OAuth clients (config takes precedence over DB)
	var googleOAuth *oauth.GoogleOAuth
	var microsoftOAuth *oauth.MicrosoftOAuth
	if cfg.OAuth.Google.ClientID != "" && cfg.OAuth.Google.ClientSecret != "" {
		googleOAuth = oauth.NewGoogleOAuth(&cfg.OAuth.Google)
		log.Printf("Google OAuth configured (from config)")
	} else if settings, err := database.GetGoogleOAuthSettings(); err == nil && settings.ClientID != "" && settings.ClientSecret != "" {
		googleOAuth = oauth.NewGoogleOAuth(&config.GoogleOAuthConfig{
			ClientID:     settings.ClientID,
			ClientSecret: settings.ClientSecret,
			RedirectURI:  settings.RedirectURI,
		})
		log.Printf("Google OAuth configured (from database)")
	}
	if cfg.OAuth.Microsoft.ClientID != "" && cfg.OAuth.Microsoft.ClientSecret != "" {
		microsoftOAuth = oauth.NewMicrosoftOAuth(&cfg.OAuth.Microsoft)
		log.Printf("Microsoft OAuth configured (from config)")
	} else if settings, err := database.GetMicrosoftOAuthSettings(); err == nil && settings.ClientID != "" && settings.ClientSecret != "" {
		microsoftOAuth = oauth.NewMicrosoftOAuth(&config.MicrosoftOAuthConfig{
			ClientID:     settings.ClientID,
			ClientSecret: settings.ClientSecret,
			RedirectURI:  settings.RedirectURI,
		})
		log.Printf("Microsoft OAuth configured (from database)")
	}

	// Determine hostname for SMTP
	hostname := "localhost"
	if cfg.Server.Domain != "" {
		hostname = cfg.Server.Domain
	} else {
		log.Printf("WARNING: server.domain is not set — outgoing SMTP will HELO as %q, which large providers reject", hostname)
	}

	// Check if TLS is configured
	hasTLS := cfg.Security.TLSCert != "" && cfg.Security.TLSKey != ""

	// DKIM signing of direct-delivery outgoing mail (one key per domain).
	dkimSigner := dkimsign.New(cfg.DKIM.Selector, cfg.DKIM.KeyDir)
	if dkimSigner == nil {
		dkimSigner = dkimsign.NewEmpty(cfg.DKIM.Selector)
	}
	// Users' own domains: keys made by the server, kept in the database.
	dkimSigner.SetResolver(func(domain string) crypto.Signer {
		k, err := database.DKIMSigner(domain)
		if err != nil {
			log.Printf("DKIM: key of %s: %v", domain, err)
			return nil
		}
		if k == nil {
			return nil
		}
		return k
	})
	if dkimSigner == nil {
		log.Printf("DKIM signing disabled (dkim.selector/dkim.key_dir not configured)")
	}

	// Initialize notification hub for IMAP IDLE support
	log.Printf("Initializing notification hub...")
	notifyHub := notify.NewHub()

	// Initialize spam analyzer for IMAP sync tasks
	log.Printf("Initializing spam analyzer...")
	spamAnalyzer := parser.NewAnalyzer(nil)

	// Initialize scheduler with all dependencies wired up
	log.Printf("Initializing task scheduler...")
	scheduler := worker.NewScheduler(worker.SchedulerDeps{
		Pool:            pool,
		Database:        database,
		IntervalSeconds: cfg.Sync.Interval,
		GoogleOAuth:     googleOAuth,
		MicrosoftOAuth:  microsoftOAuth,
		NotifyHub:       notifyHub,
		Hostname:        hostname,
		Analyzer:        spamAnalyzer,
		DKIMSigner:      dkimSigner,
	})

	// Separate source IPs for the sign-up service's free and paid senders
	// (docs/lunlun-bot-plan.md, п. 6). Off until configured.
	if len(cfg.Outbound) > 0 {
		routes := map[string]worker.OutboundRoute{}
		for class, r := range cfg.Outbound {
			ip := net.ParseIP(r.IP)
			if ip == nil || r.Helo == "" {
				log.Printf("WARNING: outbound.%s: need ip and helo — class uses the default route", class)
				continue
			}
			if !localAddress(ip) {
				log.Printf("WARNING: outbound.%s: %s is not on any interface — class uses the default route", class, ip)
				continue
			}
			routes[class] = worker.OutboundRoute{IP: ip, Helo: r.Helo}
			log.Printf("Outbound: %s senders deliver from %s as %s", class, ip, r.Helo)
		}
		scheduler.SetOutboundRoutes(routes)
	}

	// Initialize IDLE manager for persistent IMAP connections
	log.Printf("Initializing IMAP IDLE manager...")
	idleManager := imapclient.NewIdleManager(database)
	idleManager.SetSyncCallback(scheduler.TriggerSyncForAccount)
	idleManager.SetOAuthClients(googleOAuth, microsoftOAuth)
	go idleManager.Start()

	// Free anything the previous run left mid-send. status='sending' is set just
	// before a send starts and cleared only when it finishes, so a restart in
	// between strands the row: the scheduler picks up 'pending' and nothing
	// else. Done before the scheduler starts, while nothing can be in flight.
	if freed, err := database.RecoverStrandedOutboxMessages(); err != nil {
		log.Printf("Failed to recover stranded outbox messages: %v", err)
	} else if freed > 0 {
		log.Printf("Recovered %d outbox message(s) stranded in 'sending' by a previous run", freed)
	}

	// Start scheduler last — all dependencies must be ready before first sync cycle.
	go scheduler.Start()

	// Network listeners, closed on shutdown before the pool is drained.
	var listeners []namedStop

	// Initialize IMAP server (plain) WITHOUT the IDLE extension, but WITH the
	// notify hub: flag changes made through this listener must still publish
	// flags_changed for the desktop WS push (the hub is not IDLE-specific).
	log.Printf("Initializing IMAP server (plain, no IDLE)...")
	imapAddr := fmt.Sprintf("%s:%d", cfg.Server.WebHost, cfg.Server.IMAPPort)
	imapSrv := imapserver.NewWithHub(database, imapAddr, notifyHub)
	imapSrv.SetAuthLimiter(authLimiter)
	if searchIndexer != nil {
		imapSrv.SetSearchIndexer(searchIndexer)
	}
	go func() {
		if err := imapSrv.Start(); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Fatalf("IMAP server error: %v", err)
		}
	}()
	listeners = append(listeners, namedStop{"IMAP server", imapSrv.Stop})

	// Initialize IMAP TLS server WITH IDLE support (only TLS gets push notifications)
	if hasTLS && cfg.Server.IMAPTLSPort > 0 {
		log.Printf("Initializing IMAP TLS server with IDLE support...")
		imapTLSAddr := fmt.Sprintf("%s:%d", cfg.Server.WebHost, cfg.Server.IMAPTLSPort)
		imapTLSSrv, err := imapserver.NewWithTLSAndHub(database, imapTLSAddr, cfg.Security.TLSCert, cfg.Security.TLSKey, notifyHub)
		if err != nil {
			log.Printf("Failed to create IMAP TLS server: %v", err)
		} else {
			imapTLSSrv.SetAuthLimiter(authLimiter)
			if searchIndexer != nil {
				imapTLSSrv.SetSearchIndexer(searchIndexer)
			}
			go func() {
				if err := imapTLSSrv.StartTLS(); err != nil {
					log.Printf("IMAP TLS server error: %v", err)
				}
			}()
			listeners = append(listeners, namedStop{"IMAP TLS server", imapTLSSrv.Stop})
		}
	}

	// Initialize SMTP server (submission - for authenticated users).
	// Plaintext AUTH is allowed only when no TLS listener exists at all:
	// with TLS configured, clients must use the implicit-TLS port.
	log.Printf("Initializing SMTP server...")
	smtpAddr := fmt.Sprintf("%s:%d", cfg.Server.WebHost, cfg.Server.SMTPPort)
	smtpSrv := smtpserver.New(database, smtpAddr, hostname, !hasTLS)
	smtpSrv.SetAuthLimiter(authLimiter)
	smtpSrv.SetNotifyHub(notifyHub)
	smtpSrv.SetOutboxTrigger(scheduler.TriggerOutbox)
	go func() {
		if err := smtpSrv.Start(); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Fatalf("SMTP server error: %v", err)
		}
	}()
	listeners = append(listeners, namedStop{"SMTP server", smtpSrv.Stop})

	// Initialize SMTP TLS server if configured
	if hasTLS && cfg.Server.SMTPTLSPort > 0 {
		log.Printf("Initializing SMTP TLS server...")
		smtpTLSAddr := fmt.Sprintf("%s:%d", cfg.Server.WebHost, cfg.Server.SMTPTLSPort)
		smtpTLSSrv, err := smtpserver.NewWithTLS(database, smtpTLSAddr, hostname, cfg.Security.TLSCert, cfg.Security.TLSKey)
		if err != nil {
			log.Printf("Failed to create SMTP TLS server: %v", err)
		} else {
			smtpTLSSrv.SetAuthLimiter(authLimiter)
			smtpTLSSrv.SetNotifyHub(notifyHub)
			smtpTLSSrv.SetOutboxTrigger(scheduler.TriggerOutbox)
			go func() {
				if err := smtpTLSSrv.StartTLS(); err != nil {
					log.Printf("SMTP TLS server error: %v", err)
				}
			}()
			listeners = append(listeners, namedStop{"SMTP TLS server", smtpTLSSrv.Stop})
		}
	}

	// Initialize MX server (for receiving external mail) if port is configured
	if cfg.Server.SMTPMXPort > 0 {
		log.Printf("Initializing MX server with IDLE notifications and calendar sync...")
		mxAddr := fmt.Sprintf("%s:%d", cfg.Server.WebHost, cfg.Server.SMTPMXPort)
		// Баннер и ответ на EHLO — имя сервера (server.domain, как HELO
		// исходящей почты и PTR), а не адрес прослушивания: web_host
		// «0.0.0.0» давал «220 localhost», и проверки отправителя у
		// получателей видели MX, представляющийся localhost.
		mxHostname := hostname
		// Pass scheduler's calendar sync trigger to MX server
		mxSrv := smtpmx.NewWithHubAndCalendarSync(database, mxAddr, mxHostname, notifyHub, scheduler.TriggerCalendarSyncForUser)
		if hasTLS {
			if err := mxSrv.EnableSTARTTLS(cfg.Security.TLSCert, cfg.Security.TLSKey); err != nil {
				log.Printf("MX server: STARTTLS disabled, certificate not loaded: %v", err)
			}
		}
		go func() {
			if err := mxSrv.Start(); err != nil {
				log.Printf("MX server error: %v (may need root for port 25)", err)
			}
		}()
		listeners = append(listeners, namedStop{"MX server", mxSrv.Stop})
	}

	// (Removed) The inbound LDAP server face is not part of the aggregation
	// design and was a remote-crash DoS (nmcclain BER parser panics on
	// malformed packets). Contacts reach standard clients via CardDAV; LDAP is
	// used only on the inbound side (pulling a corporate GAL). See
	// docs/unified-identity-aggregation.md.

	// Initialize web server
	log.Printf("Initializing web server...")
	webSrv := web.New(database, cfg.Security.JWTSecret, cfg.Server.WebHost, cfg.Server.WebPort, cfg.Server.Locale, &cfg.OAuth)
	var outboundIPs []string
	for _, r := range cfg.Outbound {
		if net.ParseIP(r.IP) != nil {
			outboundIPs = append(outboundIPs, r.IP)
		}
	}
	sort.Strings(outboundIPs)
	webSrv.SetOutboundIPs(outboundIPs)
	webSrv.SetSyncIntervalSec(cfg.Sync.Interval)
	webSrv.SetClientIPResolver(clientIPResolver)
	webSrv.SetAuthLimiter(authLimiter)
	webSrv.SetNotifyHub(notifyHub)
	// Каталоги организаций (AD/LDAP, docs/corporate-plan.md 1.2–1.4): пароли
	// сотрудников проверяет каталог, состав сотрудников синхронизируется.
	dirService := directory.New(database, func(userID int64) {
		notifyHub.Publish(notify.Event{UserID: userID, Type: notify.EventSessionRevoked})
	})
	database.SetDirectoryPasswordCheck(dirService.CheckPassword)
	webSrv.SetDirectory(dirService)
	dirCtx, stopDirectory := context.WithCancel(context.Background())
	go dirService.Run(dirCtx)
	// Push о новой почте (ios §7, android §7): без ключа службы — выключен,
	// регистрация токенов всё равно принимается.
	pushDispatcher := newPushDispatcher(cfg.Push, database, notifyHub)
	webSrv.SetPush(pushDispatcher)
	// What device profiles tell clients to connect to. Not the listen ports:
	// this deployment binds 10993/10465 behind a firewall redirect from
	// 993/465, so a profile built from the listen config would be unusable.
	webSrv.SetPublicEndpoints(cfg.PublicWithDefaults())
	webSrv.SetRegistrationEnabled(!cfg.Security.DisableRegistration)
	if err := webSrv.SetAdminNetworks(cfg.Security.AdminNetworks); err != nil {
		log.Printf("WARNING: %v", err)
	}
	// Link with lunlun.io (internal/maillink): one account and one space for
	// mail and files.
	if f := cfg.Lunlun.SecretFile; f != "" {
		secret, err := os.ReadFile(f)
		if err != nil {
			log.Printf("WARNING: lunlun: %v — link stays off", err)
		} else {
			ll := &maillink.Lunlun{Base: cfg.Lunlun.API, Secret: []byte(strings.TrimSpace(string(secret))), SSO: cfg.Lunlun.SSO}
			webSrv.SetLunlun(ll)
			database.SetFilesBytes(func(userID int64) int64 {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				n, err := ll.FilesBytes(ctx, userID)
				if err != nil {
					log.Printf("lunlun: files of user %d: %v", userID, err)
					return 0
				}
				return n
			})
			go webSrv.RunLunlunReconcile(context.Background())
			log.Printf("Link with lunlun.io enabled (%s)", cfg.Lunlun.API)
		}
	}

	// Telegram sign-up bot API (docs/lunlun-bot-plan.md): the secret lives in
	// its own file, never in config.yaml.
	if f := cfg.BotAPI.SecretFile; f != "" {
		secret, err := os.ReadFile(f)
		if err != nil {
			log.Printf("WARNING: bot_api: %v — API stays off", err)
		} else if err := webSrv.SetBotAPI(string(secret), cfg.BotAPI.Domain, cfg.BotAPI.Networks); err != nil {
			log.Printf("WARNING: %v", err)
		} else {
			webSrv.SetBotPrices(cfg.BotAPI.Prices)
			log.Printf("Bot API enabled for domain %s, %d paid features priced", cfg.BotAPI.Domain, len(cfg.BotAPI.Prices))
			// Mailing lists ride on the bot: subscribing is done there.
			botName, publicURL := cfg.BotAPI.BotName, strings.TrimRight(cfg.BotAPI.PublicURL, "/")
			if botName == "" {
				botName = "robotohobot"
			}
			if publicURL == "" {
				publicURL = "https://mail." + cfg.BotAPI.Domain
			}
			webSrv.SetBotLinks(botName, publicURL)
			if err := database.SetAdminTg(cfg.BotAPI.AdminTg); err != nil {
				log.Printf("WARNING: bot_api.admin_tg: %v", err)
			}
			watch := cfg.BotAPI.WatchIPs
			if len(watch) == 0 {
				if addrs, err := net.LookupHost(hostname); err == nil {
					for _, a := range addrs {
						if net.ParseIP(a).To4() != nil {
							watch = append(watch, a)
						}
					}
				}
				watch = append(watch, outboundIPs...)
			}
			scheduler.SetBlacklistWatch(watch)
			log.Printf("Blacklist watch: %v", watch)
			scheduler.EnableLists(publicURL, botName)
			scheduler.EnableNoticeMail(cfg.BotAPI.Domain)
			log.Printf("Mailing lists enabled (links %s, bot @%s)", publicURL, botName)
		}
	}
	// Queueing a message is not sending it: without this hook the outbox row
	// waits for the next scheduler cycle, delaying every send by up to one
	// interval.
	webSrv.SetOutboxTrigger(scheduler.TriggerOutbox)
	// Saving an account or source lifts its login pause (rejected
	// credentials); this hook tries the new ones right away.
	webSrv.SetCycleTrigger(scheduler.TriggerCycle)
	if searchIndexer != nil {
		webSrv.SetSearchIndexer(searchIndexer)
	}
	go func() {
		if err := webSrv.Start(); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Fatalf("Web server error: %v", err)
		}
	}()
	listeners = append(listeners, namedStop{"web server", webSrv.Stop})
	// Стоит после веб-сервера в списке — останавливается раньше него (список
	// разбирается с конца): отложенные push отменяются, идущие обрываются.
	listeners = append(listeners, namedStop{"push", pushDispatcher.Stop})
	log.Printf("Web interface available at http://%s:%d", cfg.Server.WebHost, cfg.Server.WebPort)

	log.Println("✓ MailServer started successfully")
	log.Println("Press Ctrl+C to stop")

	// Wait for interrupt signal
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	sig := <-sigChan
	log.Printf("Received %v, shutting down gracefully...", sig)
	stopSearch()
	stopFeed()
	stopDirectory()

	shutdown(sigChan, scheduler, idleManager, listeners, pool, database)
}

// Shutdown budget. systemd's TimeoutStopSec (90 s by default) ends in SIGKILL;
// staying well inside it keeps the stop a clean exit and restarts fast. The
// pool gets most of it: an in-flight SMTP send should finish rather than be cut
// mid-transaction (a cut send is retried on the next start — a duplicate).
const (
	shutdownBudget  = 10 * time.Second
	poolStopTimeout = 7 * time.Second
)

// namedStop is one component to stop, with a name for the shutdown log.
type namedStop struct {
	name string
	stop func() error
}

// shutdown stops everything in dependency order and never takes longer than
// shutdownBudget.
//
// What used to hold the stop until systemd killed the process: pool.Stop
// waited for workers without a limit, and a worker in a mailbox sync could
// not return — on cancellation the sync abandoned its UID FETCH, and the
// deferred LOGOUT then waited forever for a reply queued behind the undrained
// FETCH stream (fixed in imap/client; any other ctx-blind network read can
// still hang, hence the bounded wait). The pool also closed its queues while
// the IDLE manager and TriggerOutbox could still submit — a panic, not a
// hang, but no more graceful.
func shutdown(sigChan <-chan os.Signal, scheduler *worker.Scheduler, idleManager *imapclient.IdleManager,
	listeners []namedStop, pool *worker.Pool, database *db.DB) {
	started := time.Now()

	// Last resort: whatever else hangs (a listener Close, a DB call that never
	// returns), the process still exits inside the budget instead of waiting
	// for SIGKILL. A second signal exits at once.
	watchdog := time.AfterFunc(shutdownBudget, func() {
		log.Printf("Shutdown did not finish within %v — exiting forcibly", shutdownBudget)
		os.Exit(1)
	})
	defer watchdog.Stop()
	go func() {
		if sig, ok := <-sigChan; ok {
			log.Printf("Received %v again — exiting immediately", sig)
			os.Exit(1)
		}
	}()

	// 1. No new work: stop the periodic scheduler and the IDLE watchers that
	//    trigger syncs.
	scheduler.Stop()
	idleManager.Stop()

	// 2. No new clients, in reverse order of start-up.
	for i := len(listeners) - 1; i >= 0; i-- {
		if err := listeners[i].stop(); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Printf("Stopping %s: %v", listeners[i].name, err)
		}
	}

	// 3. Let running tasks finish within the pool's share of the budget.
	//    Submits racing with this get ErrPoolStopped.
	poolErr := pool.Stop(poolStopTimeout)
	if poolErr != nil {
		log.Printf("%v — abandoning them", poolErr)
	}

	// 4. sql.DB.Close waits for queries in progress; with abandoned workers
	//    still holding connections that could be forever, so skip it then —
	//    process exit closes the sockets anyway.
	if poolErr == nil {
		if err := database.Close(); err != nil {
			log.Printf("Closing database: %v", err)
		}
	}

	log.Printf("Shutdown complete in %v", time.Since(started).Round(time.Millisecond))
}

// newPushDispatcher собирает доставку push по секции push конфига и
// подписывает её на хаб. Служба без настроек выключена; настроенная, но
// сломанная (нет файла ключа) — тоже, с ошибкой в журнале: из-за push
// почтовый сервер не должен переставать работать.
func newPushDispatcher(cfg config.PushConfig, database *db.DB, hub *notify.Hub) *push.Dispatcher {
	var senders []push.Sender
	if cfg.APNs.Enabled() {
		apns, err := push.APNsFromConfig(cfg.APNs)
		if err != nil {
			log.Printf("ERROR: push via APNs disabled: %v", err)
		} else {
			senders = append(senders, apns)
			log.Printf("Push via APNs enabled (topic %s, environment %s)", cfg.APNs.Topic, cfg.APNs.EnvironmentOrDefault())
		}
	} else {
		log.Printf("Push via APNs disabled (push.apns not configured)")
	}
	if cfg.HMS.Enabled() {
		hms, err := push.HMSFromConfig(cfg.HMS)
		if err != nil {
			log.Printf("ERROR: push via HMS disabled: %v", err)
		} else {
			senders = append(senders, hms)
			log.Printf("Push via HMS enabled (app id %s, mode %s)", cfg.HMS.AppID, hms.Mode())
		}
	} else {
		log.Printf("Push via HMS disabled (push.hms not configured)")
	}
	if cfg.RuStore.Enabled() {
		rs, err := push.RuStoreFromConfig(cfg.RuStore)
		if err != nil {
			log.Printf("ERROR: push via RuStore disabled: %v", err)
		} else {
			senders = append(senders, rs)
			log.Printf("Push via RuStore enabled (project %s)", cfg.RuStore.ProjectID)
		}
	} else {
		log.Printf("Push via RuStore disabled (push.rustore not configured)")
	}
	if cfg.FCM.ProjectID != "" {
		log.Printf("WARNING: push.fcm is not implemented — ignored")
	}
	d := push.NewDispatcher(database, push.DefaultWindow, senders...)
	d.Attach(hub)
	return d
}

// localAddress: ip is assigned to one of this host's interfaces — mail can
// leave from it.
func localAddress(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}
