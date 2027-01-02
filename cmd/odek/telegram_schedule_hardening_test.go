package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/schedule"
)

func TestTelegramSchedule_RedactsSecretsAndBlocksCrossChatView(t *testing.T) {
	st := newTGStore(t)
	secret := "sk-proj-abcdefghijklmnopqrstuvwxyz1234567890"
	job := schedule.Job{
		ID:      "job-secret",
		Name:    "deploy-" + secret,
		Cron:    "0 9 * * *",
		Task:    "curl -H 'Authorization: Bearer " + secret + "' https://example.com",
		Enabled: true,
		Deliver: schedule.Delivery{Kind: schedule.DeliverTelegram, ChatID: 222},
	}
	saved, err := st.Add(job)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := st.SaveState(schedule.RunState{
		JobID:      saved.ID,
		LastRun:    time.Now().UTC(),
		LastStatus: schedule.StatusError,
		LastError:  "upstream rejected " + secret,
	}); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	// Non-admin in chat 111 must be denied viewing chat 222's job.
	denied, _ := telegramScheduleReply(111, 10, "view "+saved.ID, st, nil, true, []int64{222}, []int64{999})
	if strings.Contains(denied, "curl") || strings.Contains(denied, secret) {
		t.Fatalf("non-admin cross-chat view leaked job details: %q", denied)
	}
	if !strings.Contains(denied, "No job with ID") {
		t.Fatalf("expected not-found denial for cross-chat view, got: %q", denied)
	}

	// Same chat (222) or admin (999) can view, but secrets must be redacted.
	viewReply, _ := telegramScheduleReply(222, 999, "view "+saved.ID, st, nil, true, []int64{222}, []int64{999})
	if strings.Contains(viewReply, secret) {
		t.Fatalf("schedule view leaked raw secret: %q", viewReply)
	}

	listReply, _ := telegramScheduleReply(222, 999, "list", st, nil, true, []int64{222}, []int64{999})
	if strings.Contains(listReply, secret) {
		t.Fatalf("schedule list leaked raw secret: %q", listReply)
	}
}

func TestTelegramTurn_SubagentInheritsRiskCapAndMediaScope(t *testing.T) {
	resolved := config.ResolvedConfig{
		Dangerous: danger.DangerousConfig{
			Classes: map[danger.RiskClass]danger.Action{
				danger.Safe:          danger.Allow,
				danger.LocalWrite:    danger.Allow,
				danger.Install:       danger.Allow,
				danger.NetworkEgress: danger.Allow,
				danger.CodeExecution: danger.Allow,
			},
		},
	}
	telegramDanger := buildTelegramDangerConfig(resolved)
	tcfg := headlessToolConfig(resolved, telegramDanger)
	tcfg.TelegramChatID = 123456

	tools := builtinTools(telegramDanger, nil, nil, 1, "", tcfg, nil)
	var del *delegateTasksTool
	for _, tl := range tools {
		if d, ok := tl.(*delegateTasksTool); ok {
			del = d
			break
		}
	}
	if del == nil {
		t.Fatal("delegate_tasks tool not found in builtinTools")
	}
	if del.telegramChatID != 123456 {
		t.Fatalf("delegateTasksTool.telegramChatID = %d, want 123456", del.telegramChatID)
	}
	// Telegram downgrades install and code_execution to prompt, so the child
	// cap must sit strictly below install (local_write).
	if del.selfMaxRisk != string(danger.LocalWrite) {
		t.Fatalf("delegateTasksTool.selfMaxRisk = %q, want %q", del.selfMaxRisk, danger.LocalWrite)
	}

	// Verify taskEnvelope → taskFileSpec JSON round-trip preserves TelegramChatID.
	env := newTaskEnvelope("t1", "goal", "", "", "trusted", "", "", nil, "trusted")
	env.ParentMaxRisk = del.selfMaxRisk
	env.TelegramChatID = del.telegramChatID
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal taskEnvelope: %v", err)
	}
	spec, err := decodeTaskFileSpec(raw)
	if err != nil {
		t.Fatalf("decodeTaskFileSpec: %v", err)
	}
	if spec.TelegramChatID != 123456 {
		t.Fatalf("decoded TelegramChatID = %d, want 123456", spec.TelegramChatID)
	}
	if spec.ParentMaxRisk != string(danger.LocalWrite) {
		t.Fatalf("decoded ParentMaxRisk = %q, want %q", spec.ParentMaxRisk, danger.LocalWrite)
	}
}
