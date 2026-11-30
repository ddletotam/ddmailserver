package web

import (
	"net/http"
)

// «Органайзер» (docs/lunlun-bot-plan.md, решение владельца 2026-11-30): the
// sign-up service's free tier is mail only; calendars, address books and
// tasks — in the app, the cabinet, CalDAV/CardDAV — come with the paid
// feature. Users of the server itself are not affected.

const organizerRequired = "Календари, контакты и задачи — платная возможность «Органайзер». Подключите её в Telegram-боте: /balance"

// organizerOK: the signed-in user may use the organizer.
func (s *Server) organizerOK(r *http.Request) bool {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		return true // the auth middleware answers
	}
	paid, err := s.database.OrganizerPaid(user.ID)
	return err != nil || paid
}

// organizerAPI gates a JSON route: 402 with the reason for the clients.
func (s *Server) organizerAPI(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.organizerOK(r) {
			respondJSON(w, http.StatusPaymentRequired, map[string]string{"error": organizerRequired, "feature": "organizer"})
			return
		}
		h(w, r)
	}
}

// organizerPage gates a cabinet page: an explanation instead of the page.
func (s *Server) organizerPage(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.organizerOK(r) {
			s.renderTemplate(w, "organizer_paywall.html", PageData{Title: "Органайзер", User: s.GetUserFromContext(r.Context())})
			return
		}
		h(w, r)
	}
}
