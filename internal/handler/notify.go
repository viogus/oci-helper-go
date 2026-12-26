package handler

import (
	"fmt"
	"log"
	"strconv"

	"github.com/viogus/oci-helper-go/internal/dingtalk"
	"github.com/viogus/oci-helper-go/internal/telegram"
)

// notifyJob is queued so notification HTTP calls never block an API response.
type notifyJob struct {
	tenantID int64
	message  string
	global   bool
}

// notify enqueues a tenant notification (falling back to global channels when
// the tenant has no override).
func (s *Server) notify(tenantID int64, message string) {
	s.enqueueNotify(notifyJob{tenantID: tenantID, message: message})
}

// notifyGlobal enqueues a message for the global notification channels.
func (s *Server) notifyGlobal(message string) {
	s.enqueueNotify(notifyJob{message: message, global: true})
}

func (s *Server) enqueueNotify(j notifyJob) {
	select {
	case s.notifyCh <- j:
	default:
		log.Printf("[notify] queue full, dropping message for tenant %d", j.tenantID)
	}
}

// notifyLoop is the single delivery worker; Telegram (30s) and DingTalk (15s)
// timeouts would otherwise be paid by the request that triggered the message.
func (s *Server) notifyLoop() {
	for {
		select {
		case j := <-s.notifyCh:
			if j.global {
				s.notifyGlobalSync(j.message)
			} else {
				s.notifySync(j.tenantID, j.message)
			}
		case <-s.stopping:
			return
		}
	}
}

// notifySync delivers an operational message to the tenant's configured
// notification recipients, falling back to the global Telegram/DingTalk
// settings when no per-tenant override exists.
func (s *Server) notifySync(tenantID int64, message string) {
	if tenantID > 0 {
		sent := false
		tgChat, _ := s.store.GetConfig(fmt.Sprintf("tenant_ntg_%d", tenantID))
		if tgChat != "" {
			if token, _ := s.store.GetConfig("telegram_token"); token != "" {
				if chatID, err := strconv.ParseInt(tgChat, 10, 64); err == nil {
					if err := telegram.New(token).SendMessage(chatID, message); err != nil {
						log.Printf("[notify] tenant %d telegram: %v", tenantID, err)
					} else {
						sent = true
					}
				}
			}
		}
		if webhook, _ := s.store.GetConfig(fmt.Sprintf("tenant_ndtalk_%d", tenantID)); webhook != "" {
			if err := validateDingTalkWebhook(webhook); err != nil {
				log.Printf("[notify] tenant %d dingtalk: invalid webhook rejected", tenantID)
			} else if err := dingtalk.New(webhook).SendText(message); err != nil {
				log.Printf("[notify] tenant %d dingtalk: %v", tenantID, err)
			} else {
				sent = true
			}
		}
		if sent {
			return
		}
	}
	s.notifyGlobalSync(message)
}

// notifyGlobalSync sends to the globally configured Telegram chat and/or
// DingTalk webhook.
func (s *Server) notifyGlobalSync(message string) {
	if chatIDStr, _ := s.store.GetConfig("telegram_chat_id"); chatIDStr != "" {
		if token, _ := s.store.GetConfig("telegram_token"); token != "" {
			if chatID, err := strconv.ParseInt(chatIDStr, 10, 64); err == nil {
				if err := telegram.New(token).SendMessage(chatID, message); err != nil {
					log.Printf("[notify] global telegram: %v", err)
				}
			}
		}
	}
	if webhook, _ := s.store.GetConfig("dingtalk_webhook"); webhook != "" {
		if err := validateDingTalkWebhook(webhook); err != nil {
			log.Printf("[notify] global dingtalk: invalid webhook rejected")
		} else if err := dingtalk.New(webhook).SendText(message); err != nil {
			log.Printf("[notify] global dingtalk: %v", err)
		}
	}
}
