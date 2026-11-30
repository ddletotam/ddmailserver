//! Live mail engine for the native client. Runs the ddmail-core providers on a
//! dedicated tokio runtime/thread, talking to the UI via command/result
//! channels. Kept apart from the bubble render worker: a layout pass and a
//! network round trip must never wait for each other.
//!
//! Account config comes from env vars for now (no login UI yet):
//!   DDMAIL_IMAP_HOST, DDMAIL_IMAP_PORT, DDMAIL_IMAP_USER, DDMAIL_IMAP_PASS,
//!   DDMAIL_IMAP_TLS (1/0), DDMAIL_EMAIL
//!   optional native mode: DDMAIL_NATIVE_URL, DDMAIL_NATIVE_TOKEN

use std::sync::Arc;
use std::sync::mpsc;

use crate::account_store as store;
use ddmail_core::cache::Cache;
use ddmail_core::event::{EngineEvent, Notifier};
use ddmail_core::imap;
use ddmail_core::imap_provider::ImapProvider;
use ddmail_core::native_provider::NativeProvider;
use ddmail_core::provider::MailProvider;
use ddmail_core::session::SessionPool;
use ddmail_core::types::{
    CHANGE_KIND_DELETE, Contact, Conversation, DesktopCalendar, DesktopCalendarEvent,
    DesktopContact, DesktopTask, DialogFoldersSave, MessageBody, MessageEnvelope, MessageRef,
    OutgoingAttachment, OutgoingMessage,
};

/// Версия схемы id диалогов (`imap::conversation_id`). Кэш помнит, под какой
/// версией он собран; при несовпадении следующий синк идёт полной выдачей,
/// которая заменяет набор целиком и вымывает ключи прошлой схемы. Поднимать
/// при ЛЮБОЙ правке формата id — иначе переписка покажется дважды, старым
/// ключом и новым.
const CONV_ID_EPOCH: &str = "2";

#[derive(Clone)]
pub struct AccountConfig {
    pub host: String,
    pub port: u16,
    pub username: String,
    pub password: String,
    pub use_tls: bool,
    pub email: String,
    pub smtp_host: String,
    pub smtp_port: u16,
    /// Исходящий сервер требует вход (тем же логином и паролем). `false` —
    /// внутренний релей без авторизации.
    pub smtp_auth: bool,
    pub native_url: Option<String>,
    pub native_token: Option<String>,
    /// Optional CardDAV addressbook-collection URL (plain-server accounts).
    pub carddav_url: Option<String>,
    /// Optional CalDAV calendar-collection URL (plain-server accounts).
    pub caldav_url: Option<String>,
    /// Google OAuth refresh token (standalone Gmail accounts). Present ⇒ DAV
    /// uses Bearer and IMAP uses XOAUTH2; the access token is minted lazily.
    pub oauth_refresh_token: Option<String>,
}

impl AccountConfig {
    /// Load from environment. Returns None if the IMAP basics aren't set.
    pub fn from_env() -> Option<Self> {
        let host = std::env::var("DDMAIL_IMAP_HOST").ok()?;
        let username = std::env::var("DDMAIL_IMAP_USER").ok()?;
        let password = std::env::var("DDMAIL_IMAP_PASS").ok()?;
        let email = std::env::var("DDMAIL_EMAIL").unwrap_or_else(|_| username.clone());
        let port =
            std::env::var("DDMAIL_IMAP_PORT").ok().and_then(|s| s.parse().ok()).unwrap_or(993);
        let use_tls = std::env::var("DDMAIL_IMAP_TLS").map(|s| s != "0").unwrap_or(true);
        let smtp_host = std::env::var("DDMAIL_SMTP_HOST").unwrap_or_else(|_| host.clone());
        let smtp_port =
            std::env::var("DDMAIL_SMTP_PORT").ok().and_then(|s| s.parse().ok()).unwrap_or(465);
        Some(AccountConfig {
            host,
            port,
            username,
            password,
            use_tls,
            email,
            smtp_host,
            smtp_port,
            smtp_auth: true,
            native_url: std::env::var("DDMAIL_NATIVE_URL").ok(),
            native_token: std::env::var("DDMAIL_NATIVE_TOKEN").ok(),
            carddav_url: std::env::var("DDMAIL_CARDDAV_URL").ok(),
            caldav_url: std::env::var("DDMAIL_CALDAV_URL").ok(),
            oauth_refresh_token: std::env::var("DDMAIL_OAUTH_REFRESH").ok(),
        })
    }

    /// All configured accounts. Source of truth is `accounts.json` (an array;
    /// secrets live in the OS keyring, see `account_store`); falls back to an
    /// env override (dev, not persisted) or a single `account.json` which is
    /// then migrated into `accounts.json`.
    pub fn load_all() -> Vec<AccountConfig> {
        if let Some(dir) = store::config_dir() {
            let _g = store::lock(&dir);
            let v = store::load_all_in(&dir, store::os_store());
            if !v.is_empty() {
                return v;
            }
        }
        // Dev env override — used as-is, never written to disk.
        if let Some(cfg) = Self::from_env() {
            return vec![cfg];
        }
        // Legacy single account — migrate it into accounts.json going forward.
        if let Some(dir) = store::config_dir() {
            let _g = store::lock(&dir);
            if let Some(cfg) = store::load_legacy_in(&dir, store::os_store()) {
                if !dir.join("accounts.json").exists() {
                    store::save_all_in(&dir, std::slice::from_ref(&cfg), store::os_store());
                }
                return vec![cfg];
            }
        }
        Vec::new()
    }

    /// Чтение-правка-запись `accounts.json` под одним замком: параллельные
    /// правки (ротация токена с одного потока, добавление учётки с другого)
    /// не затирают друг друга.
    fn update_all(f: impl FnOnce(&mut Vec<AccountConfig>) -> bool) {
        let Some(dir) = store::config_dir() else { return };
        let _g = store::lock(&dir);
        let mut all = store::load_all_in(&dir, store::os_store());
        if f(&mut all) {
            store::save_all_in(&dir, &all, store::os_store());
        }
    }

    /// Add (or replace, matched by account_key) a connection in accounts.json.
    /// Used by the connections settings — never clobbers other accounts.
    pub fn add_account(cfg: &AccountConfig) {
        let key = cfg.account_key();
        Self::update_all(|all| {
            all.retain(|a| a.account_key() != key);
            all.push(cfg.clone());
            true
        });
    }

    /// Save an edited connection in place of `old_key` (see `store::replace_in`).
    pub fn replace_account(old_key: &str, cfg: &AccountConfig) -> Result<(), String> {
        let Some(dir) = store::config_dir() else {
            return Err("Не найден каталог настроек клиента.".into());
        };
        let _g = store::lock(&dir);
        store::replace_in(&dir, old_key, cfg, store::os_store())
    }

    /// Remove a connection by account_key from accounts.json, and its secrets
    /// from the keyring.
    pub fn remove_account(account_key: &str) {
        let Some(dir) = store::config_dir() else { return };
        let _g = store::lock(&dir);
        store::remove_in(&dir, account_key, store::os_store());
    }

    /// Деинсталляция (`--forget-secrets`): стереть секреты всех учёток из
    /// keyring. Файлы удаляет сам деинсталлятор.
    pub fn forget_all_secrets() {
        let Some(dir) = store::config_dir() else { return };
        let _g = store::lock(&dir);
        store::forget_all_in(&dir, store::os_store());
    }

    /// Persist a rotated JWT (native provider's auto-refresh) back into the
    /// keyring, so the next launch starts from the fresh token instead of the
    /// stale one. `account_id` is the account email — the id the provider was
    /// built with (see build_provider).
    pub fn persist_native_token(account_id: &str, token: &str) {
        Self::update_all(|all| {
            let mut changed = false;
            for a in all.iter_mut() {
                if a.email == account_id && a.native_token.is_some() {
                    a.native_token = Some(token.to_string());
                    changed = true;
                }
            }
            changed
        });
    }

    pub fn account_key(&self) -> String {
        imap::account_key(&self.host, &self.username)
    }
}

/// Replace `cid:` inline-image references with `data:` URLs by pulling the
/// MIME parts from the provider. Runs once per body — the substituted HTML
/// is saved back to the cache, so the cost never repeats. Returns how many
/// bodies were rewritten. Provider errors leave the ref as-is (IMAP mode
/// doesn't implement inline parts yet).
fn resolve_inline_parts(
    rt: &tokio::runtime::Runtime,
    provider: &dyn MailProvider,
    bodies: &mut [MessageBody],
) -> usize {
    use std::sync::OnceLock;
    static CID_RE: OnceLock<regex::Regex> = OnceLock::new();
    let re = CID_RE.get_or_init(|| regex::Regex::new(r#"(?i)cid:([^"'\s>)]+)"#).unwrap());

    let mut rewritten = 0usize;
    for b in bodies.iter_mut() {
        let Some(html) = b.html.clone() else { continue };
        if !html.contains("cid:") {
            continue;
        }
        let cids: std::collections::HashSet<String> =
            re.captures_iter(&html).map(|c| c[1].to_string()).collect();
        let mut replaced = html.clone();
        let mut any = false;
        for cid in cids {
            match rt.block_on(provider.fetch_inline_part(b.uid, &cid)) {
                Ok(part) => {
                    let data_url = format!("data:{};base64,{}", part.mime_type, part.content_b64);
                    replaced = replaced.replace(&format!("cid:{cid}"), &data_url);
                    any = true;
                }
                Err(e) => eprintln!("inline part cid:{cid} (uid {}): {e}", b.uid),
            }
        }
        if any {
            b.html = Some(replaced);
            rewritten += 1;
        }
    }
    rewritten
}

/// A body with literally nothing to draw: no HTML, no text, no attachment
/// chips. Cached rows like this are the one case where the "bodies are
/// immutable, never refetch" rule bites: the bubble stays blank forever, and
/// a letter whose whole content WAS the attachment list (gov/EDMS mail: empty
/// text/plain part + PDFs) reads as "не отображается вообще" while the web UI
/// shows it fine. Server-side fixes to the attachment list or body extraction
/// can't reach such a row either (see docs/desktop-behavior-contract.md §4а),
/// so the fetch path treats it as missing and re-asks the server.
pub(crate) fn body_is_blank(b: &MessageBody) -> bool {
    b.attachments.is_empty()
        && b.html.as_deref().map(|s| s.trim().is_empty()).unwrap_or(true)
        && b.text.as_deref().map(|s| s.trim().is_empty()).unwrap_or(true)
}

fn build_provider(cfg: &AccountConfig) -> Arc<dyn MailProvider> {
    if let (Some(url), Some(token)) = (&cfg.native_url, &cfg.native_token) {
        Arc::new(NativeProvider::new(
            url.clone(),
            token.clone(),
            cfg.email.clone(),
            // Настоящий notifier провайдер получает в start_watching и ставит
            // себе сам. Заглушка здесь означала бы, что ротированный токен
            // некуда сообщить, и persist_native_token не вызовется никогда.
            None,
            cfg.email.clone(),
        ))
    } else {
        Arc::new(ImapProvider {
            host: cfg.host.clone(),
            port: cfg.port,
            username: cfg.username.clone(),
            password: cfg.password.clone(),
            use_tls: cfg.use_tls,
            smtp_auth: cfg.smtp_auth,
            user_email: cfg.email.clone(),
            pool: Arc::new(SessionPool::new()),
            carddav_url: cfg.carddav_url.clone(),
            caldav_url: cfg.caldav_url.clone(),
            caldav_event_uids: Arc::new(std::sync::Mutex::new(std::collections::HashMap::new())),
            caldav_collection: Arc::new(std::sync::Mutex::new(None)),
            carddav_collection: Arc::new(std::sync::Mutex::new(None)),
            carddav_contact_uids: Arc::new(std::sync::Mutex::new(std::collections::HashMap::new())),
            oauth_refresh_token: cfg.oauth_refresh_token.clone(),
            oauth_client: if cfg.oauth_refresh_token.is_some() {
                ddmail_core::oauth::load_client_creds()
            } else {
                None
            },
            oauth_access: Arc::new(std::sync::Mutex::new(None)),
        })
    }
}

/// "Our" addresses for threading: cached identities + the account email.
fn resolve_our_addrs(cache: &Cache, cfg: &AccountConfig) -> Vec<String> {
    let key = cfg.account_key();
    let mut addrs: Vec<String> = cache
        .load_identities(&key)
        .map(|ids| ids.into_iter().map(|i| i.email.to_lowercase()).collect())
        .unwrap_or_default();
    let me = cfg.email.to_lowercase();
    if !addrs.iter().any(|a| a == &me) {
        addrs.push(me);
    }
    addrs
}

/// Commands the UI sends to the engine thread.
pub enum EngineCmd {
    /// Прочитать папки диалогов с первого подключения, которое их хранит
    /// (нативный сервер). Никто не хранит — ответ `store: None`.
    FetchDialogFolders,
    /// Записать папки на сервер подключения `account_key` поверх версии
    /// `base_version`.
    SaveDialogFolders {
        account_key: String,
        doc: serde_json::Value,
        base_version: i64,
    },
    /// Прочитать группы айдентик с первого подключения, которое их хранит.
    /// Тот же протокол, что у папок диалогов.
    FetchIdentityGroups,
    SaveIdentityGroups {
        account_key: String,
        doc: serde_json::Value,
        base_version: i64,
    },
    FetchConversations {
        limit: u32,
    },
    /// `generation` is the UI's conversation-open generation; it is echoed
    /// back in `EngineResult::Messages` so the UI can drop answers that
    /// arrive after the user already switched to another conversation.
    FetchMessages {
        messages: Vec<MessageRef>,
        generation: u64,
        account_key: String,
    },
    /// Фоновая догрузка тел: те же запросы, что у `FetchMessages`, но результат
    /// только ложится в кэш — в UI не уходит ничего.
    ///
    /// Команду шлёт себе сам движок (см. `refill_body_backlog`), из UI её не
    /// отправляют: экран показывает то, что уже в кэше, а префетч существует
    /// затем, чтобы к моменту клика там лежало всё.
    PrefetchBodies {
        messages: Vec<MessageRef>,
        account_key: String,
    },
    StartWatching,
    FetchAvatar {
        email: String,
    },
    SetFlags {
        messages: Vec<MessageRef>,
        flags: String,
        add: bool,
        account_key: String,
    },
    Delete {
        messages: Vec<MessageRef>,
        account_key: String,
    },
    /// Raw RFC-822 source of one message — feeds the «Показать →
    /// Заголовки / Исходник сообщения» views.
    /// `headers_only` fetches just the header block — the viewer that wants
    /// thirty lines should not pull every attachment down first.
    FetchSource {
        folder: String,
        uid: u32,
        account_key: String,
        headers_only: bool,
    },
    /// «Спам»: blacklist the sender and purge their messages, including the
    /// given conversation rows. The real sender is resolved server-side from
    /// `message_ids`; `scope` = "address" | "domain"; `fallback_addr` is only
    /// used when the ids resolve no sender (IMAP).
    BlacklistAndPurge {
        scope: String,
        fallback_addr: String,
        message_ids: Vec<i64>,
        account_key: String,
    },
    /// «Не спам» у беседы из папки «Спам»: письма — во «Входящие».
    /// `trust` — «Не спам и доверять отправителю» (allow-правило на сервере).
    RestoreSpam {
        messages: Vec<MessageRef>,
        account_key: String,
        trust: bool,
    },
    /// `save_to = None` → в Downloads + автооткрытие (клик по чипу);
    /// `save_to = Some(path)` → в выбранный пользователем файл, без открытия.
    DownloadAttachment {
        folder: String,
        uid: u32,
        index: usize,
        filename: String,
        account_key: String,
        save_to: Option<String>,
    },
    /// Live dropdown lookup for the search-as-compose bar: matching contacts
    /// (name/email) AND matching messages (subject/body) in one round-trip.
    /// The query is echoed back in the result so the UI can drop stale answers
    /// when typing faster than the engine answers.
    SearchDropdown {
        query: String,
        limit: u32,
    },
    /// Calendar list — populates the calendar-view sidebar. Cheap when
    /// the native provider is in use; ImapProvider returns an empty
    /// list (no calendar support there).
    FetchCalendars,
    /// Re-read the identity list from the server and overwrite the cache.
    ///
    /// The ordinary refresh happens inside FetchConversations, and only on a
    /// full sync — identities change rarely enough that asking on every delta
    /// would be waste. A profile import changes them out of band, which is the
    /// one case that needs to say so explicitly.
    RefreshIdentities,
    /// Events overlapping `[from_ms, to_ms)`. `calendar_ids` empty =
    /// fetch from all the user's calendars (the engine-default).
    ///
    /// `for_reminders` — фетч ради посева напоминаний, а не ради сетки: окно
    /// считается от `now`, а не от отображаемой недели, и результат в сетку не
    /// попадает (иначе он бы её перетёр чужим окном).
    FetchCalendarEvents {
        from_ms: i64,
        to_ms: i64,
        calendar_ids: Vec<i64>,
        for_reminders: bool,
    },
    /// The unified address book. Empty `query` = the full book; a non-empty
    /// query is autocomplete/search. `query` is echoed in the result so the UI
    /// can drop stale answers.
    FetchContacts {
        query: String,
        limit: u32,
    },
    /// Tasks (VTODO) across every account. Not windowed by time the way
    /// calendar events are: most tasks have no date at all, so a window would
    /// hide the bulk of a reminders list.
    FetchTasks {
        include_completed: bool,
    },
    /// Tick a task off (or back on). The UI has already moved; this is the
    /// write that makes it stick.
    SetTaskCompletion {
        task_id: i64,
        completed: bool,
        account_key: String,
    },
    /// Address-book writes. Bodies are server-shaped JSON
    /// (full_name/emails/phones/organization/title [+ from_identity on create]).
    CreateContact {
        body: serde_json::Value,
        account_key: String,
    },
    UpdateContact {
        id: i64,
        body: serde_json::Value,
        account_key: String,
    },
    DeleteContact {
        id: i64,
        account_key: String,
    },
    /// Set the requesting user's PARTSTAT on an event (ACCEPTED/TENTATIVE/DECLINED).
    Rsvp {
        event_id: i64,
        partstat: String,
        account_key: String,
    },
    /// Create a calendar event from a server-shaped JSON body.
    CreateEvent {
        body: serde_json::Value,
        account_key: String,
    },
    /// Patch an existing event (body carries the changed fields + scope).
    PatchEvent {
        event_id: i64,
        body: serde_json::Value,
        account_key: String,
    },
    /// Delete an event.
    DeleteEvent {
        event_id: i64,
        account_key: String,
    },
    Send {
        to: Vec<String>,
        cc: Vec<String>,
        subject: String,
        body: String,
        /// HTML-версия тела из rich-text композера (пустая — уходит только
        /// text/plain-часть). Ссылается на inline-картинки через `cid:`.
        html: String,
        /// Inline-картинки тела: уже готовые вложения с `content_id`,
        /// на которые ссылается `html`. Отличаются от `attachments` (те —
        /// пути к файлам, которые читает движок).
        inline: Vec<OutgoingAttachment>,
        in_reply_to: Option<String>,
        references: Option<String>,
        /// Sending identity ("From"). None → the account's own email.
        /// The server matches it against the user's accounts/identities.
        from: Option<String>,
        /// Filesystem paths of files the user attached in the composer.
        /// Resolved to bytes (and a guessed MIME type) just before sending.
        attachments: Vec<String>,
        /// Forward mode: re-attach every attachment of this original
        /// message (downloaded from the provider) to the outgoing one.
        forward_attachments: Option<MessageRef>,
        /// Which account sends this message (reply → the conversation's
        /// account; new compose → the chosen "От кого").
        account_key: String,
    },
}

/// Results the engine sends back to the UI.
pub enum EngineResult {
    /// `partial == true`: only changed conversations (delta sync) — merge
    /// into the existing list instead of replacing it.
    Conversations {
        list: Vec<Conversation>,
        partial: bool,
    },
    /// `generation` echoes FetchMessages' (stale-answer guard).
    Messages {
        bodies: Vec<MessageBody>,
        generation: u64,
    },
    /// Live-dropdown answer. `query` lets the UI drop responses for an old
    /// query string when the user has typed past it.
    SearchDropdown {
        query: String,
        contacts: Vec<Contact>,
        messages: Vec<MessageEnvelope>,
    },
    /// A push event from the provider's background watcher.
    Event(EngineEvent),
    /// Per-account connection state ("connecting" | "connected" | "error" |
    /// "auth" — токен мёртв, нужен повторный вход, см. `EngineEvent`),
    /// tagged with the account so the UI can drive the aggregate indicator.
    AccountState {
        account_key: String,
        state: String,
    },
    /// A message was sent (server response / message-id).
    Sent(String),
    /// A mutating op (flags/delete) finished; UI should refresh.
    Done(String),
    /// A decoded avatar (RGBA) for an email address.
    Avatar {
        email: String,
        rgba: Vec<u8>,
        w: u32,
        h: u32,
    },
    /// An attachment was downloaded and saved at this path; UI opens it.
    AttachmentSaved(String),
    /// Вложение записано в явно выбранный пользователем путь («Сохранить
    /// как…») — подтверждаем инлайн-плашкой, файл НЕ открываем.
    AttachmentSavedTo(String),
    /// Raw RFC-822 source for a FetchSource request.
    Source {
        uid: u32,
        raw: String,
    },
    /// Calendar list (sidebar) — echoed back from FetchCalendars. `complete`
    /// says every account answered: тот же принцип, что у CalendarEvents —
    /// отсутствие календарей упавшего аккаунта не означает, что их удалили.
    Calendars {
        list: Vec<DesktopCalendar>,
        complete: bool,
    },
    /// Address-book rows — echoed back from FetchContacts. `query` lets the UI
    /// drop stale answers when typing faster than the engine answers.
    Contacts {
        query: String,
        list: Vec<DesktopContact>,
    },
    /// Task rows — echoed back from FetchTasks.
    Tasks(Vec<DesktopTask>),
    /// Events for the currently displayed week — echoed back from
    /// FetchCalendarEvents. `from_ms`/`to_ms` echo the requested window and
    /// `complete` says every account answered — orphaned-reminder pruning
    /// must only trust a complete fetch (a failed account's events being
    /// absent is not a deletion). `for_reminders` echoes the request flag:
    /// такой результат только сеет напоминания, сетку не трогает.
    CalendarEvents {
        events: Vec<DesktopCalendarEvent>,
        from_ms: i64,
        to_ms: i64,
        complete: bool,
        for_reminders: bool,
    },
    /// A Send command failed — surfaced to the user (toast), unlike the
    /// generic Error which only logs. Carries the human-readable reason.
    SendFailed(String),
    /// DownloadAttachment failed (fetch or write) — surfaced to the user
    /// (toast), unlike the generic Error which only logs.
    AttachmentFailed(String),
    /// Spam blacklist-and-purge succeeded: what was blocked + rows removed.
    /// The client confirms with a «✓ …» plashka.
    SpamPurged {
        rule_type: String,
        rule_value: String,
        deleted: i64,
    },
    /// Spam blacklist-and-purge failed — surfaced to the user (toast).
    SpamFailed(String),
    /// «Не спам» прошёл: столько писем вернулось во «Входящие».
    SpamRestored {
        restored: u32,
    },
    /// «Не спам» не прошёл — тост.
    SpamRestoreFailed(String),
    /// Папки диалогов. `store` — ключ подключения, которое их хранит;
    /// `None` — ни одно не хранит, папки живут в локальном файле.
    DialogFolders {
        store: Option<String>,
        version: i64,
        doc: Option<serde_json::Value>,
    },
    /// Итог записи папок: `conflict` — сервер держит чужую, более новую
    /// версию (`version`/`doc` — она).
    DialogFoldersSaved {
        version: i64,
        conflict: Option<Option<serde_json::Value>>,
    },
    /// Запись папок не удалась (сеть, сервер) — правка осталась локально.
    DialogFoldersFailed(String),
    /// Подключение `store` хранит папки, но прочитать их не вышло (сервер
    /// без эндпоинта, сеть). Хранилище — всё равно оно.
    DialogFoldersUnavailable {
        store: String,
        error: String,
    },
    /// Группы айдентик — те же четыре ответа, что у папок.
    IdentityGroups {
        store: Option<String>,
        version: i64,
        doc: Option<serde_json::Value>,
    },
    IdentityGroupsSaved {
        version: i64,
        conflict: Option<Option<serde_json::Value>>,
    },
    IdentityGroupsFailed(String),
    IdentityGroupsUnavailable {
        store: String,
        error: String,
    },
    Error(String),
}

/// Save attachment bytes into the user's Downloads dir (sanitized filename).
fn save_download(filename: &str, bytes: &[u8]) -> Result<String, String> {
    let home = std::env::var("USERPROFILE")
        .or_else(|_| std::env::var("HOME"))
        .map_err(|_| "no home dir".to_string())?;
    let dir = std::path::Path::new(&home).join("Downloads");
    std::fs::create_dir_all(&dir).map_err(|e| format!("mkdir: {e}"))?;
    // Долбанутые имена: помимо запрещённых на Windows символов, глушим
    // управляющие (переводы строк из криво разобранных MIME-заголовков) и
    // хвостовые точки/пробелы (Windows их молча отрезает — путь разъезжается).
    let safe: String = filename
        .chars()
        .map(|c| if "\\/:*?\"<>|".contains(c) || c.is_control() { '_' } else { c })
        .collect();
    let safe = safe.trim().trim_end_matches(['.', ' ']).to_string();
    let safe = if safe.is_empty() { "attachment".to_string() } else { safe };
    let path = dir.join(&safe);
    std::fs::write(&path, bytes).map_err(|e| format!("write: {e}"))?;
    Ok(path.to_string_lossy().into_owned())
}

/// Decode avatar bytes into straight-alpha RGBA. Raster formats go through
/// the `image` crate (incl. ico/bmp — the server's avatar chain ends at
/// /favicon.ico); SVG (BIMI brand logos) is rasterized via resvg at 96px.
/// The old Tauri build delegated all of this to Chromium's <img>, so the
/// native decoder has to match that breadth or avatars degrade to initials.
fn decode_avatar(bytes: &[u8], mime: &str) -> Option<(Vec<u8>, u32, u32)> {
    let looks_svg = mime.contains("svg")
        || bytes
            .get(..512)
            .map(|head| {
                let head = String::from_utf8_lossy(head);
                head.contains("<svg")
            })
            .unwrap_or(false);
    if looks_svg {
        return rasterize_svg(bytes, 96.0);
    }
    let img = image::load_from_memory(bytes).ok()?;
    let rgba = img.to_rgba8();
    let (w, h) = (rgba.width(), rgba.height());
    Some((rgba.into_raw(), w, h))
}

/// Render an SVG to RGBA at most `target` px on its longer side.
fn rasterize_svg(bytes: &[u8], target: f32) -> Option<(Vec<u8>, u32, u32)> {
    let opt = resvg::usvg::Options::default();
    let tree = resvg::usvg::Tree::from_data(bytes, &opt).ok()?;
    let size = tree.size();
    if size.width() <= 0.0 || size.height() <= 0.0 {
        return None;
    }
    let scale = target / size.width().max(size.height());
    let w = (size.width() * scale).ceil().max(1.0) as u32;
    let h = (size.height() * scale).ceil().max(1.0) as u32;
    let mut pixmap = resvg::tiny_skia::Pixmap::new(w, h)?;
    resvg::render(
        &tree,
        resvg::tiny_skia::Transform::from_scale(scale, scale),
        &mut pixmap.as_mut(),
    );
    // tiny-skia stores premultiplied RGBA; Slint expects straight alpha.
    let mut rgba = Vec::with_capacity((w * h * 4) as usize);
    for p in pixmap.pixels() {
        let c = p.demultiply();
        rgba.extend_from_slice(&[c.red(), c.green(), c.blue(), c.alpha()]);
    }
    Some((rgba, w, h))
}

/// Read each staged path into an `OutgoingAttachment`, guessing the MIME
/// type from the extension. Unreadable paths are logged and skipped rather
/// than failing the whole send.
fn resolve_attachments(paths: &[String]) -> Vec<OutgoingAttachment> {
    let mut out = Vec::with_capacity(paths.len());
    for p in paths {
        let path = std::path::Path::new(p);
        match std::fs::read(path) {
            Ok(bytes) => {
                let filename = path
                    .file_name()
                    .map(|n| n.to_string_lossy().into_owned())
                    .unwrap_or_else(|| "attachment".to_string());
                out.push(OutgoingAttachment {
                    filename,
                    mime_type: guess_mime(path),
                    content: bytes,
                    content_id: None,
                });
            }
            Err(e) => eprintln!("attachment: failed to read {p}: {e}"),
        }
    }
    out
}

/// Best-effort MIME type from a file extension. Falls back to the generic
/// binary type — the receiving MUA can still save the file by name.
fn guess_mime(path: &std::path::Path) -> String {
    let ext = path.extension().and_then(|e| e.to_str()).unwrap_or("").to_ascii_lowercase();
    match ext.as_str() {
        "png" => "image/png",
        "jpg" | "jpeg" => "image/jpeg",
        "gif" => "image/gif",
        "webp" => "image/webp",
        "svg" => "image/svg+xml",
        "pdf" => "application/pdf",
        "txt" | "log" | "md" => "text/plain",
        "html" | "htm" => "text/html",
        "csv" => "text/csv",
        "json" => "application/json",
        "xml" => "application/xml",
        "zip" => "application/zip",
        "gz" | "tgz" => "application/gzip",
        "doc" => "application/msword",
        "docx" => "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
        "xls" => "application/vnd.ms-excel",
        "xlsx" => "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
        "ppt" => "application/vnd.ms-powerpoint",
        "pptx" => "application/vnd.openxmlformats-officedocument.presentationml.presentation",
        _ => "application/octet-stream",
    }
    .to_string()
}

/// Spawn the engine thread. Returns a command sender; results arrive via `on_result`
/// (called from background threads — forward to the UI loop yourself).
/// One connected account: its cache key, config and provider. The orchestrator
/// holds a Vec of these — aggregating commands (conversations, calendars,
/// search) fan out across all; addressed commands route to one.
struct AccountConn {
    key: String,
    cfg: AccountConfig,
    provider: Arc<dyn MailProvider>,
}

/// Pick the account an addressed command targets. Falls back to the first
/// account when the key is empty/unknown (single-account, or a command issued
/// without a conversation context). `conns` is guaranteed non-empty.
/// Сколько тел уходит в одном фоновом запросе.
///
/// Компромисс между двумя провайдерами. Нативному всё равно (один POST на
/// пачку любого размера), а IMAP на каждый вызов поднимает сессию заново —
/// там чем пачка больше, тем меньше логинов. Против крупной пачки играет
/// латентность клика: движок однопоточный, и нажатие на беседу ждёт, пока
/// долетит запрос, который уже в воздухе.
const PREFETCH_CHUNK: usize = 16;

/// Сколько фоновая догрузка может не получать хода, прежде чем её пропустят
/// вперёд команд.
///
/// Очередь тел обслуживается только в пустом командном канале, а пустеет он
/// неравномерно: сразу после запуска сервер сыплет `calendar_updated` по
/// каждому календарю, и фон в этот момент почти не получает хода.
///
/// Замер 2026-09-18 на 393 беседах, 483 тела в 31 пачке: за первые 3,5 минуты
/// ушла ОДНА пачка, но за 21 минуту работы очередь разошлась целиком. То есть
/// без таймера механика работает — просто медленнее всего ровно тогда, когда
/// клиент только открыли и по беседам как раз собираются кликать.
///
/// Таймер не лечит голодание, а ставит границу худшему случаю: пока очередь
/// непуста, пачка уходит не реже чем раз в это время. Те же 467 тел в стартовом
/// шторме разойдутся за минуту вместо двадцати. Цена — интерактивная команда
/// может подождать один round-trip пачки, ровно столько же, сколько стоил бы
/// фон, поймавший простой. Пустая очередь не стоит ничего.
const PREFETCH_STARVATION: std::time::Duration = std::time::Duration::from_secs(2);

/// Пространство кэша для бесед спама подключения `key`.
fn spam_cache_key(key: &str) -> String {
    format!("{key}#spam")
}

/// Пересобрать очередь фоновой догрузки тел по свежему списку бесед.
///
/// Очередь именно ПЕРЕСОБИРАЕТСЯ, а не дополняется: она считается по кэшу,
/// поэтому всё уже скачанное (в том числе открытое пользователем руками, пока
/// очередь ждала) отваливается само, и повторная постановка одного и того же
/// невозможна. Порядок — от свежих бесед к старым: список приходит
/// отсортированным по `last_date_ts`, а новое письмо нужнее старого.
fn refill_body_backlog(
    cache: &Cache,
    convs: &[Conversation],
    backlog: &mut std::collections::VecDeque<(String, Vec<MessageRef>)>,
) {
    backlog.clear();
    // Проверка кэша — одна на аккаунт, а не на беседу: внутри это выборка по
    // первичному ключу, но лок и prepare стоят денег, и платить их за каждую
    // из двух сотен бесед незачем.
    //
    // Порциями по CACHE_PROBE_CHUNK. Лок здесь — мьютекс `Cache` движка, а не
    // общий с UI: UI-поток открывает свой `Cache` (своё соединение, WAL), так
    // что клик по беседе (`load_message_bodies` в `open_conversation`) этой
    // выборки не ждёт. Порции остаются, чтобы не держать один захват на
    // десять тысяч выборок, если `Cache` когда-нибудь станет общим.
    const CACHE_PROBE_CHUNK: usize = 500;
    let mut cached: std::collections::HashMap<String, std::collections::HashSet<(String, u32)>> =
        Default::default();
    for c in convs {
        if cached.contains_key(&c.account_key) {
            continue;
        }
        let refs: Vec<MessageRef> = convs
            .iter()
            .filter(|o| o.account_key == c.account_key)
            .flat_map(|o| o.messages.iter().cloned())
            .collect();
        let mut hit: std::collections::HashSet<(String, u32)> = Default::default();
        for part in refs.chunks(CACHE_PROBE_CHUNK) {
            hit.extend(
                cache
                    .cached_body_refs(&c.account_key, part)
                    .unwrap_or_default()
                    .into_iter()
                    .map(|m| (m.folder, m.uid)),
            );
        }
        cached.insert(c.account_key.clone(), hit);
    }

    // Пачки копятся на аккаунт, но обход идёт по общему списку — иначе
    // вся история первого аккаунта встала бы перед сегодняшней почтой
    // второго. Накопитель — вектор, а не map: недобранные пачки досылаются
    // хвостом, и из map они уходили бы в очередь в случайном порядке.
    let mut buf: Vec<(String, Vec<MessageRef>)> = Vec::new();
    let mut seen: std::collections::HashSet<(String, String, u32)> = Default::default();
    let mut total = 0usize;
    for c in convs {
        let have = cached.get(&c.account_key);
        for m in &c.messages {
            if have.is_some_and(|h| h.contains(&(m.folder.clone(), m.uid))) {
                continue;
            }
            // Одно письмо может числиться в двух беседах (склейка) — качать
            // его дважды не за чем.
            if !seen.insert((c.account_key.clone(), m.folder.clone(), m.uid)) {
                continue;
            }
            total += 1;
            let slot = match buf.iter_mut().find(|(k, _)| *k == c.account_key) {
                Some(slot) => slot,
                None => {
                    buf.push((c.account_key.clone(), Vec::new()));
                    buf.last_mut().expect("just pushed")
                }
            };
            slot.1.push(m.clone());
            if slot.1.len() >= PREFETCH_CHUNK {
                backlog.push_back((c.account_key.clone(), std::mem::take(&mut slot.1)));
            }
        }
    }
    for (key, refs) in buf {
        if !refs.is_empty() {
            backlog.push_back((key, refs));
        }
    }
    if total > 0 {
        println!("engine: prefetch queue — {total} bodies missing in {} batches", backlog.len());
    }
}

fn route<'a>(conns: &'a [AccountConn], account_key: &str) -> &'a AccountConn {
    conns.iter().find(|c| c.key == account_key).unwrap_or(&conns[0])
}

pub fn spawn(
    accounts: Vec<AccountConfig>,
    cache: Arc<Cache>,
    on_result: impl Fn(EngineResult) + Send + Sync + 'static,
) -> mpsc::Sender<EngineCmd> {
    let (tx, rx) = mpsc::channel::<EngineCmd>();
    let on_result = Arc::new(on_result);
    std::thread::spawn(move || {
        let rt = match tokio::runtime::Runtime::new() {
            Ok(rt) => rt,
            Err(e) => {
                on_result(EngineResult::Error(format!("runtime: {e}")));
                return;
            }
        };
        let conns: Vec<AccountConn> = accounts
            .into_iter()
            .map(|cfg| AccountConn { key: cfg.account_key(), provider: build_provider(&cfg), cfg })
            .collect();
        if conns.is_empty() {
            while rx.recv().is_ok() {}
            return;
        }
        // Addressed and aggregating commands now route per-account; only the
        // provider-agnostic avatar fetch still uses the first provider.
        let provider = conns[0].provider.clone();

        // Avatar fetches are bulk background work (one network round-trip
        // per cache miss, ~150 queued right after the first conversation
        // load). Everything else is interactive — a calendar/contacts click
        // must not queue behind that backlog, so avatars are parked and
        // served only while the channel is empty.
        let mut avatar_backlog: std::collections::VecDeque<String> = Default::default();
        // Тела писем, которых ещё нет в кэше, — пачками по аккаунту. Та же
        // парковка, что у аватарок: качаем, пока никто ничего не просит, и
        // уступаем дорогу первой же интерактивной команде. Наполняется после
        // каждого синка бесед (`refill_body_backlog`), поэтому «новые письма
        // во всех диалогах» оказываются на диске до того, как пользователь
        // откроет диалог, а не после.
        let mut body_backlog: std::collections::VecDeque<(String, Vec<MessageRef>)> =
            Default::default();
        // Последний удачно полученный список календарей на аккаунт. Нужен
        // ровно затем, чтобы разовая ошибка запроса не оставила UI без
        // календарей (см. FetchCalendars).
        let mut last_calendars: std::collections::HashMap<String, Vec<DesktopCalendar>> =
            Default::default();
        // Когда фон в последний раз получал ход. См. PREFETCH_STARVATION.
        let mut last_prefetch = std::time::Instant::now();
        loop {
            let mut next: Option<EngineCmd> = None;
            // Фон голодает — пропускаем одну пачку вперёд команд. Канал при
            // этом НЕ трогаем: проверка стоит до `try_recv`, поэтому ни одна
            // команда не может быть вынута и потеряна ради этой пачки.
            if !body_backlog.is_empty() && last_prefetch.elapsed() >= PREFETCH_STARVATION {
                if let Some((account_key, messages)) = body_backlog.pop_front() {
                    next = Some(EngineCmd::PrefetchBodies { messages, account_key });
                }
            }
            let mut disconnected = false;
            // Пропуск фона вперёд означает, что в этой итерации канал не
            // разбирается вовсе: команды подождут до следующей, аватарки
            // доберутся тогда же.
            while next.is_none() {
                match rx.try_recv() {
                    Ok(EngineCmd::FetchAvatar { email }) => avatar_backlog.push_back(email),
                    Ok(c) => {
                        next = Some(c);
                        break;
                    }
                    Err(std::sync::mpsc::TryRecvError::Empty) => break,
                    Err(std::sync::mpsc::TryRecvError::Disconnected) => {
                        disconnected = true;
                        break;
                    }
                }
            }
            let cmd = match next {
                Some(c) => c,
                None => {
                    // Аватарки вперёд тел: их ждёт сайдбар, на который
                    // пользователь смотрит прямо сейчас, и стоят они по
                    // одному запросу штука. Тела нужны к моменту клика,
                    // а не к этой секунде.
                    if let Some(email) = avatar_backlog.pop_front() {
                        EngineCmd::FetchAvatar { email }
                    } else if let Some((account_key, messages)) = body_backlog.pop_front() {
                        EngineCmd::PrefetchBodies { messages, account_key }
                    } else if disconnected {
                        break;
                    } else {
                        // Nothing queued, no backlog — block for the next one.
                        match rx.recv() {
                            Ok(c) => c,
                            Err(_) => break,
                        }
                    }
                }
            };
            match cmd {
                EngineCmd::FetchConversations { limit } => {
                    // Fan out: each account syncs into ITS cache namespace
                    // (delta — native asks only for conversations changed since
                    // its server-clock watermark; a full resync runs on first
                    // start and every 24h; IMAP ignores `since` and comes back
                    // full). Then load the full set from every account's cache,
                    // tag each with its account_key, merge and sort by date —
                    // one unified list. A failed account is logged and skipped,
                    // so one down server doesn't blank the others.
                    let now_s = chrono::Utc::now().timestamp();
                    for conn in &conns {
                        // Change journal: pull the tail since our cursor and
                        // apply DELETE tombstones to the cache BEFORE the delta
                        // below. This is what makes deletions-elsewhere drop off
                        // without a full resync — the conversation delta only
                        // reports changed threads, never removed ones. Providers
                        // without a journal (plain IMAP) return None → skipped.
                        let seq_key = format!("journal_seq:{}", conn.key);
                        let cur_seq: i64 =
                            cache.get_meta(&seq_key).and_then(|v| v.parse().ok()).unwrap_or(0);
                        match rt.block_on(conn.provider.fetch_changes(cur_seq)) {
                            Ok(Some(ch)) => {
                                let deletes: Vec<String> = ch
                                    .entries
                                    .iter()
                                    .filter(|e| e.kind == CHANGE_KIND_DELETE)
                                    .map(|e| e.message_id.clone())
                                    .collect();
                                if !deletes.is_empty() {
                                    match cache.apply_deletions(&conn.key, &deletes) {
                                        Ok(n) => println!(
                                            "journal [{}]: applied {n} deletions ({} tombstones)",
                                            conn.key,
                                            deletes.len()
                                        ),
                                        Err(e) => eprintln!("journal apply [{}]: {e}", conn.key),
                                    }
                                }
                                if ch.latest_seq > 0 {
                                    cache.set_meta(&seq_key, &ch.latest_seq.to_string()).ok();
                                }
                            }
                            Ok(None) => {} // no journal (IMAP) — rely on IMAP itself
                            Err(e) => eprintln!("journal fetch [{}]: {e}", conn.key),
                        }

                        let our = resolve_our_addrs(&cache, &conn.cfg);
                        let since_key = format!("conv_since:{}", conn.key);
                        let full_key = format!("conv_full_ts:{}", conn.key);
                        let epoch_key = format!("conv_id_epoch:{}", conn.key);
                        let last_full: i64 =
                            cache.get_meta(&full_key).and_then(|v| v.parse().ok()).unwrap_or(0);
                        // Схема id диалогов сменилась — прошлый кэш держит
                        // ключи старой формы. Дельта их не убирает (она
                        // сообщает только изменившиеся диалоги), так что без
                        // разового полного синка переписка висела бы в
                        // сайдбаре дважды: старым `|bob` и новым `me@own|bob`.
                        let epoch_stale =
                            cache.get_meta(&epoch_key).as_deref() != Some(CONV_ID_EPOCH);
                        let since: i64 = if epoch_stale || now_s - last_full > 24 * 3600 {
                            0
                        } else {
                            cache.get_meta(&since_key).and_then(|v| v.parse().ok()).unwrap_or(0)
                        };
                        match rt
                            .block_on(conn.provider.fetch_conversations_delta(&our, limit, since))
                        {
                            Ok((convs, server_now, partial)) => {
                                if partial && since > 0 {
                                    // Ошибку записи печатаем, а не глотаем:
                                    // молчащий `.ok()` уже прятал то, что кэш
                                    // диалогов перестал обновляться совсем.
                                    if let Err(e) = cache.upsert_conversations(&conn.key, &convs) {
                                        eprintln!("conversations upsert [{}]: {e}", conn.key);
                                    }
                                } else {
                                    // Полная выдача заменяет набор целиком —
                                    // ключи старой схемы уходят вместе с ней,
                                    // и эпоху можно зафиксировать.
                                    if let Err(e) = cache.save_conversations(&conn.key, &convs) {
                                        eprintln!("conversations save [{}]: {e}", conn.key);
                                    }
                                    cache.set_meta(&full_key, &now_s.to_string()).ok();
                                    cache.set_meta(&epoch_key, CONV_ID_EPOCH).ok();
                                }
                                if server_now > 0 {
                                    cache.set_meta(&since_key, &server_now.to_string()).ok();
                                }
                            }
                            Err(e) => eprintln!("conversations sync [{}]: {e}", conn.key),
                        }

                        // Спам — отдельный полный список в своём пространстве
                        // кэша: журнал считает спам удалением, и в общем
                        // пространстве tombstone'ы стирали бы эти беседы.
                        // `None` — у источника спама нет (IMAP), кэш не трогаем.
                        match rt.block_on(conn.provider.fetch_spam_conversations(&our, limit)) {
                            Ok(Some(convs)) => {
                                if let Err(e) =
                                    cache.save_conversations(&spam_cache_key(&conn.key), &convs)
                                {
                                    eprintln!("spam conversations save [{}]: {e}", conn.key);
                                }
                            }
                            Ok(None) => {}
                            Err(e) => eprintln!("spam conversations sync [{}]: {e}", conn.key),
                        }

                        // Identities drive the sidebar row tints. Only the IMAP
                        // path used to persist them, so native mode showed grey
                        // rows whenever the cache lacked a prior IMAP-run's
                        // identities table (e.g. after a cache reset). Refresh
                        // on a full sync (identities change rarely) OR whenever
                        // the table is empty — the latter recovers the tints
                        // without waiting for the next 24h full cycle.
                        let need_idents = since == 0
                            || cache
                                .load_identities(&conn.key)
                                .map(|v| v.is_empty())
                                .unwrap_or(true);
                        if need_idents {
                            match rt.block_on(conn.provider.fetch_identities()) {
                                Ok(idents) => {
                                    cache.save_identities(&conn.key, &idents).ok();
                                }
                                Err(e) => eprintln!("identities sync [{}]: {e}", conn.key),
                            }
                        }
                    }
                    // Merge the full set across accounts (always a replace).
                    let mut merged: Vec<Conversation> = Vec::new();
                    for conn in &conns {
                        let mut convs = cache.load_conversations(&conn.key).unwrap_or_default();
                        for c in &mut convs {
                            c.account_key = conn.key.clone();
                        }
                        merged.extend(convs);
                    }
                    merged.sort_by(|a, b| b.last_date_ts.cmp(&a.last_date_ts));
                    // Синк принёс список — значит, известно и чего не хватает
                    // в кэше тел. Ставим недостающее в фон: к клику по беседе
                    // всё уже должно лежать на диске. Спам — нет: его
                    // открывают редко, и тела качаются по клику.
                    refill_body_backlog(&cache, &merged, &mut body_backlog);
                    for conn in &conns {
                        let mut convs = cache
                            .load_conversations(&spam_cache_key(&conn.key))
                            .unwrap_or_default();
                        for c in &mut convs {
                            c.account_key = conn.key.clone();
                            c.spam = true;
                        }
                        merged.extend(convs);
                    }
                    merged.sort_by(|a, b| b.last_date_ts.cmp(&a.last_date_ts));
                    on_result(EngineResult::Conversations { list: merged, partial: false });
                }
                EngineCmd::FetchMessages { messages, generation, account_key } => {
                    let conn = route(&conns, &account_key);
                    let provider = conn.provider.clone();
                    let key = conn.key.clone();
                    let cfg = conn.cfg.clone();
                    // Bodies are immutable: a cached (folder, uid) never needs
                    // refetching, so only the refs missing from SQLite go out
                    // on the wire. Fully-cached conversation = no network at all.
                    let mut cached = cache.load_message_bodies(&key, &messages).unwrap_or_default();
                    // Heal pre-substitution cache entries: bodies cached before
                    // cid:-resolution keep broken inline-image refs forever
                    // (they never refetch) — resolve them in place and re-save.
                    let healed = resolve_inline_parts(&rt, provider.as_ref(), &mut cached);
                    if healed > 0 {
                        println!("engine: resolved inline parts in {healed} cached bodies");
                        // resave, не save: версия разбора у строки остаётся
                        // прежней, иначе устаревшее тело спряталось бы от
                        // перезапроса ниже.
                        if let Err(e) = cache.resave_message_bodies(&key, &cached) {
                            eprintln!("engine: resave healed bodies: {e}");
                        }
                    }
                    // Тела, разобранные прежней версией разбора
                    // (cache::PARSER_VERSION), — тоже промах: иначе починка
                    // разбора до уже скачанных писем не доходит никогда. Из
                    // показа они при этом не уходят — UI уже нарисовал их из
                    // кэша, и без сети старое тело лучше пустого пузыря.
                    let stale: std::collections::HashSet<(String, u32)> = cache
                        .stale_body_refs(&key, &messages)
                        .unwrap_or_else(|e| {
                            eprintln!("engine: stale body probe: {e}");
                            Vec::new()
                        })
                        .into_iter()
                        .map(|m| (m.folder, m.uid))
                        .collect();
                    if !stale.is_empty() {
                        println!(
                            "engine: {} cached bodies predate parser v{} — refetching them",
                            stale.len(),
                            ddmail_core::cache::PARSER_VERSION
                        );
                    }
                    // Blank cached rows don't count as "have" — refetching them
                    // is the only way a poisoned cache heals (see
                    // body_is_blank). Costs one request per open for a letter
                    // that really is empty; the alternative is a bubble that
                    // stays blank until someone deletes cache.db by hand.
                    let blank = cached.iter().filter(|b| body_is_blank(b)).count();
                    if blank > 0 {
                        println!("engine: {blank} cached bodies are blank — refetching them");
                    }
                    let have: std::collections::HashSet<(String, u32)> = cached
                        .iter()
                        .filter(|b| !body_is_blank(b))
                        .map(|b| (b.folder.clone(), b.uid))
                        .filter(|k| !stale.contains(k))
                        .collect();
                    // Есть что показать и без сети: каждое недостающее —
                    // устаревшее, но непустое тело из кэша.
                    let shown: std::collections::HashSet<(String, u32)> = cached
                        .iter()
                        .filter(|b| !body_is_blank(b))
                        .map(|b| (b.folder.clone(), b.uid))
                        .collect();
                    let missing: Vec<MessageRef> = messages
                        .iter()
                        .filter(|m| !have.contains(&(m.folder.clone(), m.uid)))
                        .cloned()
                        .collect();
                    if missing.is_empty() {
                        if healed > 0 {
                            // Re-emit so the UI re-renders the healed bodies.
                            on_result(EngineResult::Messages { bodies: cached, generation });
                        } else {
                            // The UI already rendered the cached bodies on open.
                            println!(
                                "engine: conversation fully cached ({} bodies) — no fetch",
                                messages.len()
                            );
                        }
                        continue;
                    }
                    println!(
                        "engine: fetching {}/{} missing bodies",
                        missing.len(),
                        messages.len()
                    );
                    let our = resolve_our_addrs(&cache, &cfg);
                    let r = rt.block_on(provider.fetch_conversation_messages(&our, &missing));
                    match r {
                        Ok(mut fetched) => {
                            resolve_inline_parts(&rt, provider.as_ref(), &mut fetched);
                            cache.save_message_bodies(&key, &fetched).ok();
                            // Hand the UI the merged full set (cache now has it all).
                            let bodies =
                                cache.load_message_bodies(&key, &messages).unwrap_or(fetched);
                            on_result(EngineResult::Messages { bodies, generation });
                        }
                        Err(e)
                            if missing
                                .iter()
                                .all(|m| shown.contains(&(m.folder.clone(), m.uid))) =>
                        {
                            // Перезапрашивали только устаревшие тела, а они уже
                            // на экране. Офлайн это штатно — тост здесь читался
                            // бы как поломка; следующее открытие повторит.
                            eprintln!(
                                "engine: refetch of stale bodies failed, keeping cached: {e}"
                            );
                            if healed > 0 {
                                on_result(EngineResult::Messages { bodies: cached, generation });
                            }
                        }
                        Err(e) => on_result(EngineResult::Error(e)),
                    }
                }
                EngineCmd::PrefetchBodies { messages, account_key } => {
                    let conn = route(&conns, &account_key);
                    let provider = conn.provider.clone();
                    let key = conn.key.clone();
                    // Пачку собрали в прошлый синк — с тех пор пользователь мог
                    // открыть эту беседу руками, и тела уже в кэше. Проверка
                    // стоит шестнадцати выборок по первичному ключу, запрос —
                    // сетевого раунд-трипа.
                    let have: std::collections::HashSet<(String, u32)> = cache
                        .cached_body_refs(&key, &messages)
                        .unwrap_or_default()
                        .into_iter()
                        .map(|m| (m.folder, m.uid))
                        .collect();
                    let missing: Vec<MessageRef> = messages
                        .into_iter()
                        .filter(|m| !have.contains(&(m.folder.clone(), m.uid)))
                        .collect();
                    if missing.is_empty() {
                        last_prefetch = std::time::Instant::now();
                        continue;
                    }
                    let our = resolve_our_addrs(&cache, &conn.cfg);
                    match rt.block_on(provider.fetch_conversation_messages(&our, &missing)) {
                        Ok(mut fetched) => {
                            // Тот же cid:-ресолвинг, что и на пути открытия:
                            // тело кэшируется навсегда, и сохранённое сырым
                            // осталось бы с битыми inline-картинками.
                            resolve_inline_parts(&rt, provider.as_ref(), &mut fetched);
                            cache.save_message_bodies(&key, &fetched).ok();
                            println!(
                                "engine: prefetched {} bodies [{key}], {} batches left",
                                fetched.len(),
                                body_backlog.len()
                            );
                        }
                        Err(e) => {
                            // Молча в лог: пользователь ничего не просил, и
                            // тост о фоновой работе он прочитает как поломку.
                            // Очередь сбрасываем целиком — раз сеть отвалилась,
                            // следующие пачки лягут в тот же таймаут и будут
                            // держать движок, пока он нужен кликам. Синк
                            // соберёт её заново.
                            eprintln!("prefetch bodies [{key}]: {e}");
                            body_backlog.clear();
                        }
                    }
                    // Ход засчитывается ПО ЗАВЕРШЕНИИ, а не в начале: пачка,
                    // которая сама шла дольше PREFETCH_STARVATION, иначе делала
                    // бы следующую немедленно подходящей — и фон пошёл бы
                    // сплошняком впереди команд, ровно наоборот к задуманному.
                    // Так между пачками гарантированно проходит окно чужой
                    // работы.
                    last_prefetch = std::time::Instant::now();
                }
                EngineCmd::FetchAvatar { email } => {
                    // Cache first — a Some(empty) is a valid negative entry
                    // (the cache expires those after a day itself), so it
                    // must NOT trigger a refetch. On a miss, fetch and save
                    // whatever came back, empty included.
                    let (bytes, mime) = match cache.get_avatar(&email) {
                        Some(hit) => hit,
                        None => {
                            let (b, m) =
                                rt.block_on(provider.fetch_avatar(&email)).unwrap_or_default();
                            cache.save_avatar(&email, &b, &m).ok();
                            (b, m)
                        }
                    };
                    if !bytes.is_empty() {
                        if let Some((rgba, w, h)) = decode_avatar(&bytes, &mime) {
                            on_result(EngineResult::Avatar { email, rgba, w, h });
                        } else {
                            eprintln!("avatar: undecodable image for {email} (mime {mime})");
                        }
                    }
                }
                EngineCmd::SetFlags { messages, flags, add, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.set_flags_batch(&messages, &flags, add)) {
                        Ok(()) => on_result(EngineResult::Done("flags".into())),
                        Err(e) => on_result(EngineResult::Error(e)),
                    }
                }
                EngineCmd::Delete { messages, account_key } => {
                    let conn = route(&conns, &account_key);
                    let provider = conn.provider.clone();
                    let key = conn.key.clone();
                    match rt.block_on(provider.delete_messages(&messages)) {
                        Ok(()) => {
                            // The conversations delta can only report CHANGED
                            // conversations — a fully-deleted one just vanishes
                            // from the full list. Reset the full-sync stamp so
                            // the refetch triggered by Done runs full.
                            cache.set_meta(&format!("conv_full_ts:{key}"), "0").ok();
                            on_result(EngineResult::Done("delete".into()));
                        }
                        Err(e) => on_result(EngineResult::Error(e)),
                    }
                }
                EngineCmd::FetchSource { folder, uid, account_key, headers_only } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    let fetched = if headers_only {
                        rt.block_on(provider.fetch_message_headers(&folder, uid))
                    } else {
                        rt.block_on(provider.fetch_message_source(&folder, uid))
                    };
                    match fetched {
                        Ok(raw) => on_result(EngineResult::Source { uid, raw }),
                        Err(e) => on_result(EngineResult::Error(e)),
                    }
                }
                EngineCmd::BlacklistAndPurge { scope, fallback_addr, message_ids, account_key } => {
                    let conn = route(&conns, &account_key);
                    let provider = conn.provider.clone();
                    let key = conn.key.clone();
                    match rt.block_on(provider.blacklist_and_purge(
                        &scope,
                        &fallback_addr,
                        &message_ids,
                    )) {
                        Ok(outcome) => {
                            println!(
                                "engine: spam purge blocked {}={} ({} rule(s)), removed {} messages",
                                outcome.rule_type,
                                outcome.rule_value,
                                outcome.rule_count,
                                outcome.deleted
                            );
                            // Conversations vanish — force the next list
                            // refetch to run full (same as Delete).
                            cache.set_meta(&format!("conv_full_ts:{key}"), "0").ok();
                            on_result(EngineResult::SpamPurged {
                                rule_type: outcome.rule_type,
                                rule_value: outcome.rule_value,
                                deleted: outcome.deleted,
                            });
                        }
                        Err(e) => on_result(EngineResult::SpamFailed(e)),
                    }
                }
                EngineCmd::RestoreSpam { messages, account_key, trust } => {
                    let conn = route(&conns, &account_key);
                    let provider = conn.provider.clone();
                    let key = conn.key.clone();
                    match rt.block_on(provider.restore_spam(&messages, trust)) {
                        Ok(restored) => {
                            println!("engine: restored {restored} messages from spam");
                            // Письма вернулись во «Входящие» — следующий список
                            // берём полным, как после удаления: дельта по
                            // updated_at старого сервера их не принесла бы.
                            cache.set_meta(&format!("conv_full_ts:{key}"), "0").ok();
                            on_result(EngineResult::SpamRestored { restored });
                        }
                        Err(e) => on_result(EngineResult::SpamRestoreFailed(e)),
                    }
                }
                EngineCmd::DownloadAttachment {
                    folder,
                    uid,
                    index,
                    filename,
                    account_key,
                    save_to,
                } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.fetch_attachment(&folder, uid, index)) {
                        Ok((bytes, _mime)) => match save_to {
                            Some(path) => match std::fs::write(&path, &bytes) {
                                Ok(()) => on_result(EngineResult::AttachmentSavedTo(path)),
                                Err(e) => on_result(EngineResult::AttachmentFailed(format!(
                                    "запись {path}: {e}"
                                ))),
                            },
                            None => match save_download(&filename, &bytes) {
                                Ok(path) => on_result(EngineResult::AttachmentSaved(path)),
                                Err(e) => on_result(EngineResult::AttachmentFailed(e)),
                            },
                        },
                        Err(e) => on_result(EngineResult::AttachmentFailed(e)),
                    }
                }
                EngineCmd::SearchDropdown { query, limit } => {
                    // Contacts come from the local cache (instant); messages
                    // hit the provider. Failures on either side degrade
                    // gracefully so a missing contact index doesn't blank
                    // the dropdown.
                    // Fan out across all accounts and merge (each cache is
                    // namespaced by key; each provider searches its own mail),
                    // capped at the total limit.
                    let mut contacts = Vec::new();
                    let mut messages = Vec::new();
                    for conn in &conns {
                        if contacts.len() < limit as usize {
                            if let Ok(c) = cache.search_contacts(&conn.key, &query, limit) {
                                contacts.extend(c);
                            }
                        }
                        if let Ok(m) =
                            rt.block_on(conn.provider.search_messages(&conn.cfg.email, &query))
                        {
                            messages.extend(m);
                        }
                    }
                    contacts.truncate(limit as usize);
                    on_result(EngineResult::SearchDropdown { query, contacts, messages });
                }
                EngineCmd::RefreshIdentities => {
                    // Unconditional, unlike the cached check in
                    // FetchConversations: the whole point of this command is
                    // that the caller already knows the cache is stale.
                    for conn in &conns {
                        match rt.block_on(conn.provider.fetch_identities()) {
                            Ok(idents) => {
                                println!("[idents] refreshed {} for {}", idents.len(), conn.key);
                                cache.save_identities(&conn.key, &idents).ok();
                            }
                            Err(e) => eprintln!("identities refresh [{}]: {e}", conn.key),
                        }
                    }
                }
                EngineCmd::FetchCalendars => {
                    // Fan out across every account and tag each calendar with
                    // its owner — one unified list, no primary account.
                    let t0 = std::time::Instant::now();
                    let mut all = Vec::new();
                    let mut complete = true;
                    for conn in &conns {
                        match rt.block_on(conn.provider.list_calendars()) {
                            Ok(mut cals) => {
                                for c in cals.iter_mut() {
                                    c.account_key = conn.key.clone();
                                }
                                last_calendars.insert(conn.key.clone(), cals.clone());
                                all.extend(cals);
                            }
                            Err(e) => {
                                eprintln!("list_calendars [{}]: {e}", conn.key);
                                complete = false;
                                // Ошибка запроса — это не «календари удалили».
                                // Отдать вместо них пустоту значит сломать
                                // форму создания события: сохранять станет
                                // некуда, причём молча. Держим последний
                                // удачный список этого аккаунта.
                                if let Some(prev) = last_calendars.get(&conn.key) {
                                    all.extend(prev.iter().cloned());
                                }
                            }
                        }
                    }
                    println!(
                        "[cal] FetchCalendars: {} cals in {}ms{}",
                        all.len(),
                        t0.elapsed().as_millis(),
                        if complete { "" } else { " (partial)" }
                    );
                    on_result(EngineResult::Calendars { list: all, complete });
                }
                EngineCmd::FetchContacts { query, limit } => {
                    let mut all = Vec::new();
                    for conn in &conns {
                        let r = if query.trim().is_empty() {
                            rt.block_on(conn.provider.list_contacts(limit))
                        } else {
                            rt.block_on(conn.provider.search_contacts(&query, limit))
                        };
                        match r {
                            Ok(mut list) => {
                                for c in list.iter_mut() {
                                    c.account_key = conn.key.clone();
                                }
                                all.extend(list);
                            }
                            Err(e) => eprintln!("fetch_contacts [{}]: {e}", conn.key),
                        }
                    }
                    on_result(EngineResult::Contacts { query, list: all });
                }
                EngineCmd::FetchTasks { include_completed } => {
                    let mut all = Vec::new();
                    for conn in &conns {
                        match rt.block_on(conn.provider.fetch_tasks(include_completed)) {
                            Ok(mut list) => {
                                for t in list.iter_mut() {
                                    t.account_key = conn.key.clone();
                                }
                                all.extend(list);
                            }
                            Err(e) => eprintln!("fetch_tasks [{}]: {e}", conn.key),
                        }
                    }
                    // Undated tasks sort last: they are the ones with no
                    // urgency to convey, and putting them on top would bury
                    // whatever actually has a deadline.
                    all.sort_by(|a, b| match (a.due, b.due) {
                        (Some(x), Some(y)) => x.cmp(&y),
                        (Some(_), None) => std::cmp::Ordering::Less,
                        (None, Some(_)) => std::cmp::Ordering::Greater,
                        (None, None) => a.summary.cmp(&b.summary),
                    });
                    on_result(EngineResult::Tasks(all));
                }
                EngineCmd::SetTaskCompletion { task_id, completed, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.set_task_completion(task_id, completed)) {
                        // A recurring task ticked off is moved to its next
                        // occurrence and stays to be done: the server answers
                        // «not completed» — re-read the list for its new date.
                        Ok(now) if now != completed => on_result(EngineResult::Done("tasks".into())),
                        Ok(_) => {}
                        Err(e) => {
                            eprintln!("set_task_completion {task_id}: {e}");
                            // Re-read rather than guess: the optimistic tick in the
                            // UI is now wrong, and the server's answer is the only
                            // one worth showing.
                            on_result(EngineResult::Error(format!("Не удалось изменить задачу: {e}")));
                        }
                    }
                }
                EngineCmd::CreateContact { body, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.create_contact(body)) {
                        Ok(_) => on_result(EngineResult::Done("contact".into())),
                        Err(e) => on_result(EngineResult::Error(format!("create_contact: {e}"))),
                    }
                }
                EngineCmd::UpdateContact { id, body, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.update_contact(id, body)) {
                        Ok(_) => on_result(EngineResult::Done("contact".into())),
                        Err(e) => on_result(EngineResult::Error(format!("update_contact: {e}"))),
                    }
                }
                EngineCmd::DeleteContact { id, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.delete_contact(id)) {
                        Ok(_) => on_result(EngineResult::Done("contact".into())),
                        Err(e) => on_result(EngineResult::Error(format!("delete_contact: {e}"))),
                    }
                }
                EngineCmd::FetchCalendarEvents { from_ms, to_ms, calendar_ids, for_reminders } => {
                    let t0 = std::time::Instant::now();
                    let mut all = Vec::new();
                    // A calendar-filtered fetch is a subset by construction —
                    // never let the orphan pruning treat it as the full truth.
                    // Ни одного подключения — тоже не истина: пустой ответ
                    // «полного» фетча вычистил бы все напоминания окна, хотя
                    // мы просто ничего не спросили (фетч до коннекта).
                    let mut complete = calendar_ids.is_empty() && !conns.is_empty();
                    for conn in &conns {
                        match rt.block_on(conn.provider.fetch_calendar_events(
                            from_ms,
                            to_ms,
                            &calendar_ids,
                        )) {
                            Ok(mut evs) => {
                                for e in evs.iter_mut() {
                                    e.account_key = conn.key.clone();
                                }
                                all.extend(evs);
                            }
                            Err(e) => {
                                complete = false;
                                eprintln!("fetch_calendar_events [{}]: {e}", conn.key);
                            }
                        }
                    }
                    println!(
                        "[cal] FetchCalendarEvents{}: {} events in {}ms{}",
                        if for_reminders { " (посев)" } else { "" },
                        all.len(),
                        t0.elapsed().as_millis(),
                        if complete { "" } else { " (partial)" }
                    );
                    on_result(EngineResult::CalendarEvents {
                        events: all,
                        from_ms,
                        to_ms,
                        complete,
                        for_reminders,
                    });
                }
                EngineCmd::Rsvp { event_id, partstat, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.rsvp_event(event_id, &partstat)) {
                        Ok(_) => on_result(EngineResult::Done("rsvp".into())),
                        Err(e) => on_result(EngineResult::Error(format!("rsvp: {e}"))),
                    }
                }
                EngineCmd::CreateEvent { body, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.create_event(body)) {
                        Ok(_) => on_result(EngineResult::Done("rsvp".into())),
                        Err(e) => on_result(EngineResult::Error(format!("create_event: {e}"))),
                    }
                }
                EngineCmd::PatchEvent { event_id, body, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.patch_event(event_id, body)) {
                        Ok(_) => on_result(EngineResult::Done("rsvp".into())),
                        Err(e) => on_result(EngineResult::Error(format!("patch_event: {e}"))),
                    }
                }
                EngineCmd::DeleteEvent { event_id, account_key } => {
                    let provider = route(&conns, &account_key).provider.clone();
                    match rt.block_on(provider.delete_event(event_id)) {
                        Ok(_) => on_result(EngineResult::Done("rsvp".into())),
                        Err(e) => on_result(EngineResult::Error(format!("delete_event: {e}"))),
                    }
                }
                EngineCmd::Send {
                    to,
                    cc,
                    subject,
                    body,
                    html,
                    inline,
                    in_reply_to,
                    references,
                    from,
                    attachments,
                    forward_attachments,
                    account_key,
                } => {
                    let conn = route(&conns, &account_key);
                    let provider = conn.provider.clone();
                    let key = conn.key.clone();
                    let cfg = conn.cfg.clone();
                    let mut outgoing = resolve_attachments(&attachments);
                    // Inline-картинки тела идут теми же вложениями, но с
                    // content_id — SMTP-слой сам завернёт их в multipart/related.
                    outgoing.extend(inline);
                    // Forward mode: pull the original's attachments from the
                    // provider and re-attach them as-is. Failures of single
                    // parts are logged, not fatal — the text still goes out.
                    if let Some(orig) = forward_attachments {
                        let metas = cache
                            .load_message_bodies(&key, std::slice::from_ref(&orig))
                            .ok()
                            .and_then(|mut v| v.pop())
                            .map(|b| b.attachments)
                            .unwrap_or_default();
                        for meta in metas.iter() {
                            match rt.block_on(provider.fetch_attachment(
                                &orig.folder,
                                orig.uid,
                                meta.index,
                            )) {
                                Ok((bytes, mime)) => outgoing.push(OutgoingAttachment {
                                    filename: meta.filename.clone(),
                                    mime_type: if mime.is_empty() {
                                        "application/octet-stream".into()
                                    } else {
                                        mime
                                    },
                                    content: bytes,
                                    content_id: None,
                                }),
                                Err(e) => eprintln!(
                                    "forward: attachment {} ({}) failed: {e}",
                                    meta.index, meta.filename
                                ),
                            }
                        }
                    }
                    let msg = OutgoingMessage {
                        from: from.unwrap_or_else(|| cfg.email.clone()),
                        to,
                        cc,
                        subject,
                        html,
                        text: body,
                        in_reply_to,
                        references,
                        attachment_paths: Vec::new(),
                        inline_paths: Vec::new(),
                        attachments: outgoing,
                    };
                    let r = rt.block_on(provider.send_message(&cfg.smtp_host, cfg.smtp_port, &msg));
                    match r {
                        Ok(id) => on_result(EngineResult::Sent(id)),
                        // Distinct from the generic Error: the UI toasts this
                        // so a failed send is never silently swallowed.
                        Err(e) => on_result(EngineResult::SendFailed(e)),
                    }
                }
                EngineCmd::FetchDialogFolders => {
                    let mut answered = false;
                    for conn in &conns {
                        match rt.block_on(conn.provider.fetch_dialog_folders()) {
                            Ok(Some(d)) => {
                                on_result(EngineResult::DialogFolders {
                                    store: Some(conn.key.clone()),
                                    version: d.version,
                                    doc: d.doc,
                                });
                                answered = true;
                                break;
                            }
                            Ok(None) => {}
                            Err(e) => {
                                // Хранящее подключение не ответило — не
                                // «папок нет» и не «подключения нет»: UI
                                // остаётся на кэше и говорит, почему.
                                eprintln!("dialog folders [{}]: {e}", conn.key);
                                on_result(EngineResult::DialogFoldersUnavailable {
                                    store: conn.key.clone(),
                                    error: e,
                                });
                                answered = true;
                                break;
                            }
                        }
                    }
                    if !answered {
                        on_result(EngineResult::DialogFolders {
                            store: None,
                            version: 0,
                            doc: None,
                        });
                    }
                }
                EngineCmd::SaveDialogFolders { account_key, doc, base_version } => {
                    let conn = route(&conns, &account_key);
                    match rt.block_on(conn.provider.save_dialog_folders(&doc, base_version)) {
                        Ok(DialogFoldersSave::Saved(version)) => {
                            on_result(EngineResult::DialogFoldersSaved { version, conflict: None })
                        }
                        Ok(DialogFoldersSave::Conflict(cur)) => {
                            on_result(EngineResult::DialogFoldersSaved {
                                version: cur.version,
                                conflict: Some(cur.doc),
                            })
                        }
                        Err(e) => {
                            eprintln!("save dialog folders [{}]: {e}", conn.key);
                            on_result(EngineResult::DialogFoldersFailed(e));
                        }
                    }
                }
                EngineCmd::FetchIdentityGroups => {
                    let mut answered = false;
                    for conn in &conns {
                        match rt.block_on(conn.provider.fetch_identity_groups()) {
                            Ok(Some(d)) => {
                                on_result(EngineResult::IdentityGroups {
                                    store: Some(conn.key.clone()),
                                    version: d.version,
                                    doc: d.doc,
                                });
                                answered = true;
                                break;
                            }
                            Ok(None) => {}
                            Err(e) => {
                                eprintln!("identity groups [{}]: {e}", conn.key);
                                on_result(EngineResult::IdentityGroupsUnavailable {
                                    store: conn.key.clone(),
                                    error: e,
                                });
                                answered = true;
                                break;
                            }
                        }
                    }
                    if !answered {
                        on_result(EngineResult::IdentityGroups {
                            store: None,
                            version: 0,
                            doc: None,
                        });
                    }
                }
                EngineCmd::SaveIdentityGroups { account_key, doc, base_version } => {
                    let conn = route(&conns, &account_key);
                    match rt.block_on(conn.provider.save_identity_groups(&doc, base_version)) {
                        Ok(DialogFoldersSave::Saved(version)) => {
                            on_result(EngineResult::IdentityGroupsSaved { version, conflict: None })
                        }
                        Ok(DialogFoldersSave::Conflict(cur)) => {
                            on_result(EngineResult::IdentityGroupsSaved {
                                version: cur.version,
                                conflict: Some(cur.doc),
                            })
                        }
                        Err(e) => {
                            eprintln!("save identity groups [{}]: {e}", conn.key);
                            on_result(EngineResult::IdentityGroupsFailed(e));
                        }
                    }
                }
                EngineCmd::StartWatching => {
                    // Start a watcher per account. start_watching spawns its
                    // worker on the runtime and returns, so the loop stays
                    // responsive. The notifier tags ConnectionState events with
                    // the account so the UI's aggregate indicator knows the source.
                    for conn in &conns {
                        let akey = conn.key.clone();
                        let sink = on_result.clone();
                        let notifier: Notifier = Arc::new(move |ev| match ev {
                            EngineEvent::ConnectionState { state, .. } => {
                                sink(EngineResult::AccountState {
                                    account_key: akey.clone(),
                                    state,
                                })
                            }
                            other => sink(EngineResult::Event(other)),
                        });
                        if let Err(e) = rt.block_on(conn.provider.start_watching(notifier)) {
                            eprintln!("watch [{}]: {e}", conn.key);
                            on_result(EngineResult::AccountState {
                                account_key: conn.key.clone(),
                                state: "error".into(),
                            });
                        } else if conn.cfg.native_url.is_none() {
                            // IMAP doesn't report connection state; assume
                            // connected once the idle watcher started (real
                            // tracking comes with P3 reconnect).
                            on_result(EngineResult::AccountState {
                                account_key: conn.key.clone(),
                                state: "connected".into(),
                            });
                        }
                    }
                }
            }
        }
    });
    tx
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Кэш в temp-каталоге, который убирает за собой — тот же приём, что у
    /// тестов напоминалок (`reminders::tests::TempCache`): каталогом владеет
    /// `tempfile::TempDir` и удаляет его в своём `Drop`, поля дропаются в
    /// порядке объявления (сначала SQLite отпускает файлы, потом уходит
    /// каталог), а `Deref` позволяет передавать `&cache` как `&Cache`.
    struct TempCache {
        cache: Cache,
        _dir: tempfile::TempDir,
    }

    impl std::ops::Deref for TempCache {
        type Target = Cache;
        fn deref(&self) -> &Cache {
            &self.cache
        }
    }

    fn temp_cache() -> TempCache {
        let dir =
            tempfile::Builder::new().prefix("ddmail_prefetch_test_").tempdir().expect("tempdir");
        let cache = Cache::new(dir.path().to_path_buf()).expect("cache");
        TempCache { cache, _dir: dir }
    }

    fn mref(folder: &str, uid: u32) -> MessageRef {
        MessageRef { folder: folder.into(), uid, message_id: format!("<{uid}@test>"), seen: true }
    }

    fn conv(id: &str, account_key: &str, ts: i64, refs: Vec<MessageRef>) -> Conversation {
        Conversation {
            id: id.into(),
            label: id.into(),
            avatar_hash: String::new(),
            received_by: "me@test".into(),
            counterparts: Vec::new(),
            is_group: false,
            last_date: String::new(),
            last_date_ts: ts,
            last_subject: String::new(),
            unread_count: 0,
            total_count: refs.len() as u32,
            messages: refs,
            draft: None,
            account_key: account_key.into(),
            merged: false,
            spam: false,
        }
    }

    fn body(folder: &str, uid: u32) -> MessageBody {
        MessageBody {
            uid,
            folder: folder.into(),
            subject: "s".into(),
            from: "a@test".into(),
            from_addr: "a@test".into(),
            to: Vec::new(),
            cc: Vec::new(),
            date: String::new(),
            date_ts: 0,
            html: None,
            text: Some("text".into()),
            attachments: Vec::new(),
            is_outgoing: false,
            message_id: format!("<{uid}@test>"),
            in_reply_to: String::new(),
            references: Vec::new(),
            raw_headers: String::new(),
        }
    }

    fn queued(
        backlog: &std::collections::VecDeque<(String, Vec<MessageRef>)>,
    ) -> Vec<(String, u32)> {
        backlog.iter().flat_map(|(k, refs)| refs.iter().map(move |m| (k.clone(), m.uid))).collect()
    }

    /// Уже закэшированное тело в очередь не попадает, дубль из склеенной
    /// беседы — тоже, а порядок идёт от свежей беседы к старой.
    #[test]
    fn prefetch_queue_skips_cached_and_dedupes() {
        let cache = temp_cache();
        cache.save_message_bodies("acc", &[body("INBOX", 2)]).unwrap();

        let convs = vec![
            conv("new", "acc", 200, vec![mref("INBOX", 1), mref("INBOX", 2)]),
            conv("old", "acc", 100, vec![mref("INBOX", 1), mref("INBOX", 3)]),
        ];
        let mut backlog = Default::default();
        refill_body_backlog(&cache, &convs, &mut backlog);

        assert_eq!(queued(&backlog), vec![("acc".to_string(), 1), ("acc".to_string(), 3)]);
    }

    /// Пачки режутся по PREFETCH_CHUNK, и каждая адресована своему аккаунту.
    #[test]
    fn prefetch_queue_chunks_per_account() {
        let cache = temp_cache();
        let many: Vec<MessageRef> =
            (1..=PREFETCH_CHUNK as u32 + 3).map(|u| mref("INBOX", u)).collect();
        let convs =
            vec![conv("a", "acc-a", 200, many), conv("b", "acc-b", 100, vec![mref("INBOX", 1)])];
        let mut backlog = Default::default();
        refill_body_backlog(&cache, &convs, &mut backlog);

        let sizes: Vec<(String, usize)> =
            backlog.iter().map(|(k, refs)| (k.clone(), refs.len())).collect();
        assert_eq!(
            sizes,
            vec![
                ("acc-a".to_string(), PREFETCH_CHUNK),
                ("acc-a".to_string(), 3),
                ("acc-b".to_string(), 1),
            ]
        );
    }

    /// Пересборка не копит: второй вызов по тем же беседам даёт ту же очередь,
    /// а не удвоенную.
    #[test]
    fn prefetch_queue_is_rebuilt_not_appended() {
        let cache = temp_cache();
        let convs = vec![conv("a", "acc", 100, vec![mref("INBOX", 1)])];
        let mut backlog = Default::default();
        refill_body_backlog(&cache, &convs, &mut backlog);
        refill_body_backlog(&cache, &convs, &mut backlog);
        assert_eq!(queued(&backlog), vec![("acc".to_string(), 1)]);

        // Тело доехало — очередь пустеет сама.
        cache.save_message_bodies("acc", &[body("INBOX", 1)]).unwrap();
        refill_body_backlog(&cache, &convs, &mut backlog);
        assert!(backlog.is_empty());
    }
}
