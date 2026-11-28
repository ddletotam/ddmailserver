package client

import (
	"github.com/ddletotam/ddmailserver/internal/addrlist"
	"github.com/ddletotam/ddmailserver/internal/models"
)

func parseRecipientsFromOutbox(msg *models.OutboxMessage) []string {
	var recipients []string
	for _, addr := range splitAddresses(msg.To) {
		if addr != "" {
			recipients = append(recipients, addr)
		}
	}
	for _, addr := range splitAddresses(msg.Cc) {
		if addr != "" {
			recipients = append(recipients, addr)
		}
	}
	for _, addr := range splitAddresses(msg.Bcc) {
		if addr != "" {
			recipients = append(recipients, addr)
		}
	}
	return recipients
}

// splitAddresses: see addrlist.Split. Shared by both send paths — the relay
// (SendTask) and direct MX (DirectSendTask) — and by the sending limits.
func splitAddresses(s string) []string { return addrlist.Split(s) }

func extractEmailAddr(s string) string { return addrlist.Extract(s) }
