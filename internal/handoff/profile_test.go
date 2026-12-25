package handoff

import (
	"testing"
)

func TestEventActions_SplitScopedState(t *testing.T) {
	act := EventActions{
		StateDelta: map[string]any{
			"app:version":   "2.0",
			"user:locale":   "zh-TW",
			"temp:scratch":  42,
			"current_phase": "phase1",
		},
		TransferToAgent: "verifier",
		TransferReason:  "ready for audit",
	}
	app, user, temp, sess := act.SplitScopedState()
	if app["version"] != "2.0" || user["locale"] != "zh-TW" || temp["scratch"] != 42 || sess["current_phase"] != "phase1" {
		t.Fatalf("unexpected scoped split: app=%v user=%v temp=%v sess=%v", app, user, temp, sess)
	}
}

func TestStructuredProfileStore_XattrDirectRead(t *testing.T) {
	ps, err := NewStructuredProfileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.SetField("main", "agent_prefs", "preferred_shell", "zsh"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if err := ps.SetField("main", "agent_prefs", "max_retries", "3"); err != nil {
		t.Fatalf("SetField: %v", err)
	}

	got, err := ps.GetField("main", "agent_prefs", "preferred_shell")
	if err != nil || got != "zsh" {
		t.Fatalf("GetField got=%q err=%v", got, err)
	}

	all, err := ps.RetrieveProfile("main", "agent_prefs")
	if err != nil || len(all) != 2 || all["max_retries"] != "3" {
		t.Fatalf("RetrieveProfile got=%v err=%v", all, err)
	}
}
