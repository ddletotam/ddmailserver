package web

import (
	"context"
	"crypto/subtle"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ddletotam/ddmailserver/internal/maillink"
	"github.com/gorilla/mux"
)

// Связка с lunlun.io (internal/maillink, docs/lunlun-bot-plan.md).
//
//	GET /api/link/v1/space/{user}  — для lunlun: квота и место почты (напрямую на 127.0.0.1, с секретом)
//
// Переход без пароля — как OAuth с state: принимающая сторона сначала ставит
// браузеру метку (cookie), выдающая вписывает её в пропуск, и пропуск
// принимается только этим браузером (иначе ссылка с чужим пропуском молча
// входила бы в чужую учётку — проверка 2026-11-28).
//
//	в файлы:  /sso/lunlun → lunlun.io/sso/begin (метка) → /sso/issue?s= → lunlun.io/sso?t=
//	в почту:  /sso/begin (метка) → lunlun.io/sso/issue?s= → /sso?t=

type lunlunLink struct {
	client   *maillink.Lunlun
	verifier *maillink.Verifier
}

// SetLunlun switches the link with lunlun.io on.
func (s *Server) SetLunlun(c *maillink.Lunlun) {
	if c == nil || len(c.Secret) == 0 {
		return
	}
	s.lunlun = &lunlunLink{client: c, verifier: maillink.NewVerifier(c.Secret)}
}

func (s *Server) registerLunlunRoutes() {
	s.router.HandleFunc("/api/link/v1/space/{user:[0-9]+}", s.handleLinkSpace).Methods("GET")
	s.router.HandleFunc("/sso", s.handleSSOFromLunlun).Methods("GET")
	s.router.HandleFunc("/sso/begin", s.handleSSOBegin).Methods("GET")
}

const ssoStateCookie = "mail_sso"

// lunlunURL is a path on lunlun.io next to its /sso.
func (l *lunlunLink) lunlunURL(path string) string {
	return strings.TrimSuffix(l.client.SSO, "/sso") + path
}

func (s *Server) handleLinkSpace(w http.ResponseWriter, r *http.Request) {
	l := s.lunlun
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if l == nil || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-IP") != "" ||
		!ok || subtle.ConstantTimeCompare([]byte(tok), l.client.Secret) != 1 {
		http.NotFound(w, r)
		return
	}
	id, _ := strconv.ParseInt(mux.Vars(r)["user"], 10, 64)
	sp, err := s.database.SpaceOf(id)
	if err != nil {
		log.Printf("link: space of %d: %v", id, err)
		respondError(w, http.StatusInternalServerError, "internal")
		return
	}
	respondJSON(w, http.StatusOK, sp)
}

// HandleSSOToLunlun: the cabinet's «Файлы» — lunlun.io marks the browser
// first and sends it back to /sso/issue.
func (s *Server) HandleSSOToLunlun(w http.ResponseWriter, r *http.Request) {
	if s.lunlun == nil {
		http.Redirect(w, r, "https://lunlun.io", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, s.lunlun.lunlunURL("/sso/begin"), http.StatusSeeOther)
}

// HandleSSOIssue gives the signed-in user a ticket into lunlun.io for the
// browser lunlun.io marked with s.
func (s *Server) HandleSSOIssue(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	state := r.URL.Query().Get("s")
	if s.lunlun == nil || user == nil || !maillink.ValidState(state) {
		http.Redirect(w, r, "https://lunlun.io", http.StatusSeeOther)
		return
	}
	if ok, _ := s.database.HasLunlunLink(user.ID); !ok {
		http.Redirect(w, r, "https://lunlun.io", http.StatusSeeOther)
		return
	}
	t := maillink.Sign(s.lunlun.client.Secret, user.ID, maillink.AudLunlun, state, time.Now())
	http.Redirect(w, r, s.lunlun.client.SSO+"?t="+t, http.StatusSeeOther)
}

// handleSSOBegin: «Почта» in lunlun.io — mark this browser, then ask
// lunlun.io for a ticket.
func (s *Server) handleSSOBegin(w http.ResponseWriter, r *http.Request) {
	if s.lunlun == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	state := maillink.NewState()
	http.SetCookie(w, &http.Cookie{Name: ssoStateCookie, Value: state, Path: "/sso", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(maillink.StateCookieTTL.Seconds())})
	http.Redirect(w, r, s.lunlun.lunlunURL("/sso/issue")+"?s="+state, http.StatusSeeOther)
}

// handleSSOFromLunlun: the ticket from lunlun.io, accepted only by the
// browser /sso/begin marked.
func (s *Server) handleSSOFromLunlun(w http.ResponseWriter, r *http.Request) {
	if s.lunlun == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	state := ""
	if c, err := r.Cookie(ssoStateCookie); err == nil {
		state = c.Value
	}
	http.SetCookie(w, &http.Cookie{Name: ssoStateCookie, Value: "", Path: "/sso", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode, MaxAge: -1})
	id, err := s.lunlun.verifier.Verify(r.URL.Query().Get("t"), maillink.AudMail, state, time.Now())
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	u, err := s.database.GetUserByID(id)
	if err != nil || u.Blocked() || u.IsAdmin() || u.IsMailbox() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	token, err := GenerateToken(u.ID, u.Username, s.jwtSecret)
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.SetSessionCookie(w, r, token)
	http.Redirect(w, r, "/domains", http.StatusSeeOther)
}

// ProvisionLunlun makes the lunlun.io account of a service user; password ""
// — a random one (the user signs in through the cabinet, or resets it in the
// bot, which sets both).
func (s *Server) ProvisionLunlun(ctx context.Context, userID int64, address, password string) {
	if s.lunlun == nil {
		return
	}
	if password == "" {
		p, _, err := newBotPassword()
		if err != nil {
			return
		}
		password = p
	}
	id, err := s.lunlun.client.CreateUser(ctx, address, password, userID)
	if err != nil {
		log.Printf("link: lunlun account for %s: %v", address, err)
		return
	}
	if err := s.database.SetLunlunLink(userID, id); err != nil {
		log.Printf("link: %v", err)
		return
	}
	log.Printf("link: lunlun account %d for %s", id, address)
}

// lunlunPassword keeps the lunlun.io password the same as the mail one.
func (s *Server) lunlunPassword(ctx context.Context, userID int64, password string) {
	if s.lunlun == nil {
		return
	}
	if ok, _ := s.database.HasLunlunLink(userID); !ok {
		return
	}
	if err := s.lunlun.client.SetPassword(ctx, userID, password); err != nil {
		log.Printf("link: lunlun password of user %d: %v", userID, err)
	}
}

// RunLunlunReconcile gives every service user without a lunlun.io account one,
// hourly — for sign-ups made while lunlun was down and those before the link.
func (s *Server) RunLunlunReconcile(ctx context.Context) {
	if s.lunlun == nil {
		return
	}
	for {
		if s.bot != nil {
			users, err := s.database.ServiceUsersWithoutLunlun(50)
			if err != nil {
				log.Printf("link: reconcile: %v", err)
			}
			for _, u := range users {
				c, cancel := context.WithTimeout(ctx, 15*time.Second)
				s.ProvisionLunlun(c, u.UserID, u.Username+"@"+s.bot.domain, "")
				cancel()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}
