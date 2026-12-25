package checkin

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MiCat-S/mibot-lite/internal/app"
	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/store"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func TestScheduledCheckinTracksAndResumesUntouchedTargets(t *testing.T) {
	r := command.New(nil, slog.New(slog.DiscardHandler))
	defer r.Abort()
	saved := store.New(filepath.Join(t.TempDir(), "checkin.json"), defaults)
	s := &service{a: &app.App{Registry: r}, store: saved}
	day := time.Date(2026, 11, 7, 12, 0, 0, 0, shanghai)
	if err := saved.Update(func(c *config) error {
		c.RunTime, c.RunTimeEnd = "10:00", ""
		c.Targets = []signTarget{{ID: "a", Name: "A", Target: "me", Command: "/first", Enabled: true}, {ID: "b", Name: "B", Target: "me", Command: "/second", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	started, ended := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(r.Lifecycle())
	defer cancel()
	fake := telegram.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		if req, ok := in.(*tg.MessagesSendMessageRequest); ok && req.Message == "/first" {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		t.Errorf("unexpected RPC %T", in)
		return errors.New("unexpected RPC")
	})
	peers := bot.NewPeerCache()
	peers.SetSelf(1)
	client := bot.FromAPI(tg.NewClient(fake), peers, &tg.User{ID: 1}, slog.New(slog.DiscardHandler))
	go func() { s.tick(ctx, client, day); close(ended) }()
	<-started
	if r.Busy() != 1 {
		t.Errorf("active sign-in not tracked: %d", r.Busy())
	}
	if r.Quiesce(context.Background(), time.Millisecond) {
		t.Error("maintenance passed active sign-in")
	}
	cancel()
	<-ended
	cfg, _ := saved.Read()
	if cfg.LastRunDate != "" || len(cfg.Attempted) != 1 || cfg.Attempted[0] != "a" {
		t.Fatalf("interrupted progress: %+v", cfg)
	}
	// 新建服务模拟重启，只继续 B；A 可能已经送达，不能重发。
	oldGap, oldWait, oldPoll := gap, replyWait, pollEvery
	gap, replyWait, pollEvery = 0, time.Second, time.Millisecond
	defer func() { gap, replyWait, pollEvery = oldGap, oldWait, oldPoll }()
	f := &fakeBot{nextID: 10, reply: func(id int) *tg.Message { return botMessage(id+1, "OK", nil) }}
	// B 改用假机器人能解析的用户名。
	saved.Update(func(c *config) error { c.Targets[1].Target = "@sign_bot"; return nil })
	restarted := &service{a: s.a, store: saved}
	restarted.tick(r.Lifecycle(), fakeClient(t, f), day)
	if len(f.sent) != 2 || f.sent[0] != "/second" {
		t.Fatalf("replayed or missed target: %v", f.sent)
	}
	cfg, _ = saved.Read()
	if cfg.LastRunDate != dateOf(day) {
		t.Fatal("completed resumed run not saved")
	}
}

func TestCheckinOvernightPreservesPlanAcrossMidnight(t *testing.T) {
	oldWait, oldPoll := replyWait, pollEvery
	replyWait, pollEvery = time.Second, time.Millisecond
	defer func() { replyWait, pollEvery = oldWait, oldPoll }()
	day := time.Date(2026, 11, 7, 0, 0, 0, 0, shanghai)
	s := &service{store: store.New(filepath.Join(t.TempDir(), "checkin.json"), defaults)}
	s.store.Update(func(c *config) error {
		c.RunTime, c.RunTimeEnd = "22:00", "02:00"
		c.PlannedDate, c.CurrentRunTime = dateOf(day), "01:59"
		c.Targets = []signTarget{{ID: "a", Name: "A", Target: "@sign_bot", Command: "/sign", Enabled: true}}
		return nil
	})
	f := &fakeBot{nextID: 10, reply: func(id int) *tg.Message { return botMessage(id+1, "OK", nil) }}
	client := fakeClient(t, f)
	for _, at := range []time.Time{day.Add(22 * time.Hour), day.Add(24 * time.Hour), day.Add(25 * time.Hour)} {
		s.tick(context.Background(), client, at)
	}
	cfg, _ := s.store.Read()
	if len(f.sent) != 0 || cfg.PlannedDate != dateOf(day) || cfg.CurrentRunTime != "01:59" {
		t.Fatalf("future plan replaced or executed early: %+v %v", cfg, f.sent)
	}
	s.tick(context.Background(), client, day.Add(25*time.Hour+59*time.Minute))
	s.tick(context.Background(), client, day.Add(26*time.Hour))
	cfg, _ = s.store.Read()
	if len(f.sent) != 2 || cfg.LastRunDate != dateOf(day) {
		t.Fatalf("overnight did not run once: %+v %v", cfg, f.sent)
	}
}

func TestDelayedPlanKeepsWindowDate(t *testing.T) {
	day := time.Date(2026, 11, 7, 0, 0, 0, 0, shanghai)
	for _, tt := range []struct {
		start, end, slot string
		hours            int
	}{
		{"23:59", "", "23:59", 24},      // 固定时间，延迟跨午夜
		{"10:00", "11:00", "10:59", 11}, // 超出结束时间
		{"22:00", "02:00", "01:59", 26}, // 跨午夜时段
		{"10:00", "10:00", "09:59", 34}, // 延迟跨过下一轮开始时间
	} {
		cfg := config{RunTime: tt.start, RunTimeEnd: tt.end, RandomDelay: 5}
		cfg.plan(dateOf(day), func(n int) int { return n - 1 })
		due := day.Add(time.Duration(tt.hours)*time.Hour + 4*time.Minute - time.Millisecond)
		if cfg.CurrentRunTime != tt.slot || cfg.NextRunAt != due.UnixMilli() {
			t.Fatalf("%s-%s: %+v, want %s at %v", tt.start, tt.end, cfg, tt.slot, due)
		}
		for _, now := range []time.Time{due.Add(-time.Minute), due, due.Add(time.Minute)} {
			if got := scheduleDate(cfg, now); got != dateOf(day) {
				t.Errorf("plan at %v changed to %s at %v", due, got, now)
			}
		}
		if got := scheduleDate(cfg, due.AddDate(0, 0, 1)); got == dateOf(day) {
			t.Errorf("expired plan still active: %+v", cfg)
		}
	}
}

func TestCheckinDelaySurvivesRestart(t *testing.T) {
	r := command.New(nil, slog.New(slog.DiscardHandler))
	defer r.Abort()
	path := filepath.Join(t.TempDir(), "checkin.json")
	s := &service{a: &app.App{Registry: r}, store: store.New(path, defaults)}
	day := time.Date(2026, 11, 7, 0, 0, 0, 0, shanghai)
	if err := s.store.Update(func(c *config) error {
		// 旧版已经挑好分钟，还没有把额外延迟算进来。
		c.PlannedDate, c.CurrentRunTime, c.RandomDelay = dateOf(day), "10:37", 5
		c.Targets = []signTarget{{ID: "a", Target: "@sign_bot", Command: "/sign", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f := &fakeBot{reply: func(id int) *tg.Message { return botMessage(id+1, "OK", nil) }}
	client := fakeClient(t, f)
	s.tick(t.Context(), client, day)
	cfg, err := s.store.Read()
	slot := day.Add(10*time.Hour + 37*time.Minute)
	due := time.UnixMilli(cfg.NextRunAt)
	if err != nil || cfg.CurrentRunTime != "10:37" || due.Before(slot) || !due.Before(slot.Add(5*time.Minute)) {
		t.Fatalf("wrong delayed plan: %+v %v", cfg, err)
	}
	// 从磁盘重启，临近执行时刻也不重新抽延迟，等待时允许自动更新。
	s.store = store.New(path, defaults)
	if wake := s.tick(t.Context(), client, due.Add(-time.Millisecond)); !wake.Equal(due) || len(f.sent) != 0 || r.Busy() != 0 {
		t.Fatalf("wake %v, want %v, sent %v, busy %d", wake, due, f.sent, r.Busy())
	}
	if !r.Quiesce(t.Context(), time.Second) {
		t.Fatal("pending delay blocked update")
	}
	s.tick(t.Context(), client, due)
	if len(f.sent) != 0 {
		t.Fatal("sent during maintenance")
	}
	r.Resume()
	s.store = store.New(path, defaults)
	s.tick(t.Context(), client, due.Add(time.Minute))
	s.tick(t.Context(), client, due.Add(2*time.Minute))
	cfg, err = s.store.Read()
	if err != nil || cfg.NextRunAt != due.UnixMilli() || cfg.LastRunDate != dateOf(day) || len(f.sent) != 2 || f.sent[0] != "/sign" {
		t.Fatalf("expected one catch-up: %+v %v %v", cfg, f.sent, err)
	}
}

func TestPendingCheckinSettingsAndManualRun(t *testing.T) {
	s := &service{store: store.New(filepath.Join(t.TempDir(), "checkin.json"), defaults)}
	f := &fakeBot{reply: func(id int) *tg.Message { return botMessage(id+1, "OK", nil) }}
	inv := &command.Invocation{Client: fakeClient(t, f), Message: &bot.Message{Peer: &tg.PeerUser{UserID: 1}, ID: 1}}
	run := func(args ...string) {
		t.Helper()
		inv.Args = args
		if err := s.handle(t.Context(), inv); err != nil {
			t.Fatal(err)
		}
	}
	today := dateOf(time.Now())
	if err := s.store.Update(func(c *config) error {
		c.RunTime, c.RunTimeEnd, c.RandomDelay = "23:59", "", 10
		c.Targets = []signTarget{{ID: "a", Target: "@sign_bot", Command: "/sign", Enabled: true}}
		c.plan(today, func(int) int { return 5 * 60_000 })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run("config")
	cfg, _ := s.store.Read()
	due := time.UnixMilli(cfg.NextRunAt).In(shanghai)
	if !strings.Contains(f.edited, due.Format(time.DateTime)) {
		t.Fatalf("want %v in %s", due, f.edited)
	}
	// 当晚手动完成后，延迟到次日凌晨的同一轮不再执行。
	run()
	s.tick(t.Context(), inv.Client, due)
	cfg, err := s.store.Read()
	if err != nil || cfg.LastRunDate != today || len(f.sent) != 1 || f.sent[0] != "/sign" {
		t.Fatalf("manual check-in repeated: %+v %v %v", cfg, f.sent, err)
	}
	run("set", "delay", "0")
	if cfg, _ = s.store.Read(); cfg.NextRunAt != 0 || cfg.PlannedDate != "" || cfg.CurrentRunTime != "" {
		t.Fatalf("old plan survived delay change: %+v", cfg)
	}
	s.tick(t.Context(), inv.Client, due)
	run("reset")
	if cfg, _ = s.store.Read(); cfg.NextRunAt != 0 || cfg.PlannedDate != "" || cfg.LastRunDate != "" {
		t.Fatalf("reset left a plan: %+v", cfg)
	}
}

func TestCanceledCheckinBeforeAttemptDoesNotConsumeTarget(t *testing.T) {
	s := &service{store: store.New(filepath.Join(t.TempDir(), "checkin.json"), defaults)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.runAll(ctx, nil, []signTarget{{ID: "a"}}, "手动", "2026/11/7")
	cfg, _ := s.store.Read()
	if !errors.Is(err, context.Canceled) || len(cfg.Attempted) != 0 || cfg.LastRunDate != "" {
		t.Fatalf("%v %+v", err, cfg)
	}
}

func TestCheckinAttemptMustPersistBeforeSend(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "file")
	s := &service{store: store.New(filepath.Join(parent, "checkin.json"), defaults)}
	// 先正常读入配置，再让后续写入失败。
	if _, err := s.store.Read(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parent, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fake := telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error { calls++; return errors.New("unexpected send") })
	peers := bot.NewPeerCache()
	peers.SetSelf(1)
	client := bot.FromAPI(tg.NewClient(fake), peers, &tg.User{ID: 1}, slog.New(slog.DiscardHandler))
	if _, err := s.runAll(context.Background(), client, []signTarget{{ID: "a", Target: "me"}}, "手动", "2026/11/7"); err == nil {
		t.Fatal("ignored persistence failure")
	}
	if calls != 0 {
		t.Fatalf("sent without durable attempt: %d", calls)
	}
	cfg, _ := s.store.Read()
	if len(cfg.Attempted) != 0 || cfg.LastRunDate != "" {
		t.Fatalf("failed write polluted cached state: %+v", cfg)
	}
}

func TestCanceledTargetResolutionDoesNotConsumeAttempt(t *testing.T) {
	s := &service{store: store.New(filepath.Join(t.TempDir(), "checkin.json"), defaults)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := telegram.InvokeFunc(func(_ context.Context, in bin.Encoder, _ bin.Decoder) error {
		if _, ok := in.(*tg.ContactsResolveUsernameRequest); !ok {
			t.Errorf("sent during resolution: %T", in)
		}
		cancel()
		return context.Canceled
	})
	peers := bot.NewPeerCache()
	peers.SetSelf(1)
	client := bot.FromAPI(tg.NewClient(fake), peers, &tg.User{ID: 1}, slog.New(slog.DiscardHandler))
	_, err := s.runAll(ctx, client, []signTarget{{ID: "a", Target: "@sign_bot"}}, "手动", "2026/11/7")
	cfg, _ := s.store.Read()
	if !errors.Is(err, context.Canceled) || len(cfg.Attempted) != 0 {
		t.Fatalf("read-only resolve consumed attempt: %v %+v", err, cfg)
	}
}
