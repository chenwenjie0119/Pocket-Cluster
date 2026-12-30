package hoststate

import (
	"strings"
	"testing"
	"time"
)

func TestUpdateNormalizesLevel(t *testing.T) {
	tr := New(time.Minute)
	cases := []struct {
		in        string
		throttled bool
		wantLevel string
	}{
		{"critical", true, LevelCritical},
		{"  HIGH ", true, LevelHigh},
		{"normal", false, LevelNormal},
		{"", true, LevelHigh},    // 空 level 按降级态推断
		{"", false, LevelNormal}, // 空 level 且未降级
		{"bogus", true, LevelHigh},
		{"bogus", false, LevelNormal},
	}
	for _, c := range cases {
		got := tr.Update(State{Level: c.in, Throttled: c.throttled})
		if got.Level != c.wantLevel {
			t.Errorf("level %q throttled=%v -> %q, want %q", c.in, c.throttled, got.Level, c.wantLevel)
		}
	}
}

func TestUpdateClampsPct(t *testing.T) {
	tr := New(time.Minute)
	if got := tr.Update(State{Pct: 138.5}); got.Pct != 100 {
		t.Errorf("pct 138.5 -> %v, want 100", got.Pct)
	}
	if got := tr.Update(State{Pct: -3}); got.Pct != 0 {
		t.Errorf("pct -3 -> %v, want 0", got.Pct)
	}
}

func TestUpdateSanitizesStopped(t *testing.T) {
	tr := New(time.Minute)
	many := make([]string, 0, 64)
	for i := 0; i < 64; i++ {
		many = append(many, "pocket-worker-"+strings.Repeat("x", i%3)+string(rune('a'+i%26)))
	}
	got := tr.Update(State{Level: LevelHigh, Throttled: true, Stopped: append([]string{"  ", "pocket-worker-2", "pocket-worker-2"}, many...)})
	if len(got.Stopped) > maxStoppedItems {
		t.Fatalf("stopped len %d exceeds cap %d", len(got.Stopped), maxStoppedItems)
	}
	if got.Stopped[0] != "pocket-worker-2" {
		t.Errorf("blank entry not dropped / order broken: %v", got.Stopped)
	}
	seen := map[string]bool{}
	for _, n := range got.Stopped {
		if seen[n] {
			t.Errorf("duplicate entry %q", n)
		}
		seen[n] = true
	}
}

func TestViewBeforeAnyReport(t *testing.T) {
	tr := New(time.Minute)
	v := tr.View()
	if v.Available || v.Stale {
		t.Fatalf("fresh tracker should be unavailable and not stale: %+v", v)
	}
	if v.State != nil {
		t.Fatalf("state should be nil before any report, got %+v", v.State)
	}
	if v.TTLSeconds != 60 {
		t.Errorf("ttl seconds = %d, want 60", v.TTLSeconds)
	}
}

func TestViewStaleAfterTTL(t *testing.T) {
	tr := New(10 * time.Millisecond)
	tr.Update(State{Level: LevelNormal, Pct: 40})
	if v := tr.View(); !v.Available || v.Stale || v.State == nil {
		t.Fatalf("just-updated state should be available and fresh: %+v", v)
	}
	time.Sleep(25 * time.Millisecond)
	if v := tr.View(); !v.Stale {
		t.Fatalf("state should be stale after TTL: %+v", v)
	}
}

func TestViewCopiesStopped(t *testing.T) {
	tr := New(time.Minute)
	stopped := []string{"pocket-worker-2"}
	tr.Update(State{Level: LevelHigh, Throttled: true, Stopped: stopped})
	stopped[0] = "mutated-by-caller"

	v := tr.View()
	if v.State == nil {
		t.Fatal("state should be present after update")
	}
	if v.State.Stopped[0] != "pocket-worker-2" {
		t.Fatalf("tracker shares backing array with caller: %v", v.State.Stopped)
	}
	v.State.Stopped[0] = "mutated-by-view"
	if again := tr.View(); again.State.Stopped[0] != "pocket-worker-2" {
		t.Fatalf("view exposes internal slice: %v", again.State.Stopped)
	}
}

func TestNewDefaultsTTL(t *testing.T) {
	tr := New(0)
	if v := tr.View(); v.TTLSeconds <= 0 {
		t.Fatalf("non-positive ttl should fall back to default, got %d", v.TTLSeconds)
	}
}
