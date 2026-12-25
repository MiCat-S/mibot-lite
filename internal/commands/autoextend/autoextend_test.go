package autoextend

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/store"
)

func shanghaiTime(clock string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04", clock, shanghai)
	if err != nil {
		panic(err)
	}
	return parsed
}

func TestParseShutdown(t *testing.T) {
	extended := "实例 ct083 原到期 2026-12-25 10:00，已延长 72 小时，新关机时间 2026-12-28 10:00:30"
	if got, want := parseShutdown(extended), time.Date(2026, 12, 28, 10, 0, 30, 0, shanghai).UnixMilli(); got != want {
		t.Errorf("extended: %v, want %v", time.UnixMilli(got), time.UnixMilli(want))
	}
	if got := parseShutdown("ct083 将于 2026-12-25 10:00 关机"); got != shanghaiTime("2026-12-25 10:00").UnixMilli() {
		t.Errorf("notice: %v", time.UnixMilli(got))
	}
	if parseShutdown("没有时间") != 0 {
		t.Error("no time should parse to 0")
	}
}

// 提前量要大于 0、小于一次延长的时长。
func TestValidTiming(t *testing.T) {
	for _, item := range []struct {
		hours, lead int
		ok          bool
	}{{72, 45, true}, {1, 60, false}, {1, 59, true}, {72, 0, false}} {
		err := target{ExtendHours: item.hours, LeadMinutes: item.lead}.validTiming()
		if (err == nil) != item.ok {
			t.Errorf("hours %d lead %d: %v", item.hours, item.lead, err)
		}
	}
}

var extendBot = &tg.User{ID: 42, AccessHash: 7, Bot: true, Username: "ext_bot"}

// fakeTelegram 冒充和 @ext_bot 的对话：messages 是机器人发的消息，onClick 模拟机器人收到回调后怎么做。
type fakeTelegram struct {
	mu       sync.Mutex
	messages []*tg.Message
	clicks   int
	receipts []string
	clickErr error
	answer   string
	onClick  func(f *fakeTelegram)
}

func (f *fakeTelegram) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch request := input.(type) {
	case *tg.MessagesGetHistoryRequest:
		var history []tg.MessageClass
		for index := len(f.messages) - 1; index >= 0 && len(history) < request.Limit; index-- {
			history = append(history, f.messages[index])
		}
		return respond(output, &tg.MessagesMessages{Messages: history, Users: []tg.UserClass{extendBot}})
	case *tg.MessagesGetBotCallbackAnswerRequest:
		f.clicks++
		if f.clickErr != nil {
			return f.clickErr
		}
		if f.onClick != nil {
			f.onClick(f)
		}
		return respond(output, &tg.MessagesBotCallbackAnswer{Message: f.answer, CacheTime: 0})
	case *tg.ContactsResolveUsernameRequest:
		return respond(output, &tg.ContactsResolvedPeer{Peer: &tg.PeerUser{UserID: 42}, Users: []tg.UserClass{extendBot}})
	case *tg.MessagesSendMessageRequest:
		f.receipts = append(f.receipts, request.Message)
		return respond(output, &tg.UpdateShortSentMessage{ID: 1000 + len(f.receipts), Date: int(time.Now().Unix())})
	}
	return tgerr.New(400, "UNEXPECTED_REQUEST")
}

func respond(output bin.Decoder, value bin.Encoder) error {
	var buffer bin.Buffer
	if err := value.Encode(&buffer); err != nil {
		return err
	}
	return output.Decode(&buffer)
}

func notice(id int, text string, button bool) *tg.Message {
	message := &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: 42}, Message: text, Date: int(time.Now().Unix())}
	message.SetFromID(&tg.PeerUser{UserID: 42})
	if button {
		message.SetReplyMarkup(&tg.ReplyInlineMarkup{Rows: []tg.KeyboardInlineButtonRow{{Buttons: []tg.KeyboardInlineButton{
			{Text: "延长 72 小时", Type: &tg.InlineButtonTypeCallback{Data: []byte("extend:ct083")}},
		}}}})
	}
	return message
}

func setup(t *testing.T, fake *fakeTelegram, item target) (*service, *bot.Client) {
	t.Helper()
	confirmWait, confirmEvery = 50*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { confirmWait, confirmEvery = 20*time.Second, 2*time.Second })
	saved := store.New(filepath.Join(t.TempDir(), "autoextend.json"), defaults)
	if err := saved.Update(func(doc *document) error { doc.Targets = []target{item}; return nil }); err != nil {
		t.Fatal(err)
	}
	peers := bot.NewPeerCache()
	peers.SetSelf(1)
	peers.RememberUsers([]tg.UserClass{extendBot})
	client := bot.FromAPI(tg.NewClient(fake), peers, &tg.User{ID: 1}, slog.New(slog.DiscardHandler))
	return newService(nil, saved), client
}

func baseTarget() target {
	return target{ID: "ct083", Bot: "@ext_bot", ChatID: "42", Keyword: "ct083", ButtonText: "延长", ExtendHours: 72, LeadMinutes: 45, Enabled: true}
}

func stored(t *testing.T, s *service) target {
	t.Helper()
	doc, err := s.store.Read()
	if err != nil || len(doc.Targets) != 1 {
		t.Fatalf("read: %v %+v", err, doc)
	}
	return doc.Targets[0]
}

// 扫描认出通知上的关机时间和按钮，排在关机前 45 分钟点。
func TestScanSchedulesClick(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{notice(10, "ct083 将于 2026-12-26 10:00 关机", true)}}
	s, client := setup(t, fake, baseTarget())
	s.scan(t.Context(), client, baseTarget(), "测试", shanghaiTime("2026-12-25 12:00"))
	got := stored(t, s).State
	if got.ShutdownAt != shanghaiTime("2026-12-26 10:00").UnixMilli() || got.NextClickAt != shanghaiTime("2026-12-26 09:15").UnixMilli() {
		t.Fatalf("state %+v", got)
	}
	if !strings.Contains(got.ScanResult, "延长按钮在消息 10") || fake.clicks != 0 {
		t.Errorf("scan result %q, clicks %d", got.ScanResult, fake.clicks)
	}
}

// 点完机器人把通知改成「已延长」：按新的关机时间排下一次，回执发到收藏夹。
func TestAttemptSucceeds(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{notice(10, "ct083 将于 2026-12-26 10:00 关机", true)}}
	fake.onClick = func(f *fakeTelegram) {
		f.messages[0] = notice(10, "ct083 原到期 2026-12-26 10:00，已延长，新关机时间 2026-12-29 10:00", false)
	}
	s, client := setup(t, fake, baseTarget())
	ok, message := s.attempt(t.Context(), client, stored(t, s), "测试", false, shanghaiTime("2026-12-26 09:15"))
	if !ok || fake.clicks != 1 {
		t.Fatalf("ok=%v clicks=%d %q", ok, fake.clicks, message)
	}
	got := stored(t, s).State
	if got.ShutdownAt != shanghaiTime("2026-12-29 10:00").UnixMilli() || got.NextClickAt != shanghaiTime("2026-12-29 09:15").UnixMilli() {
		t.Errorf("state %+v", got)
	}
	if len(fake.receipts) != 1 || !strings.Contains(fake.receipts[0], "已延长") {
		t.Errorf("receipts %q", fake.receipts)
	}
}

// 对话里早就有一条「已延长」，点完机器人没再回：不能把旧的当成这次的确认。
func TestAttemptIgnoresOldConfirmation(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{
		notice(9, "ct083 原到期 2026-12-23 10:00，已延长，新关机时间 2026-12-26 10:00", false),
		notice(10, "ct083 将于 2026-12-26 10:00 关机", true),
	}}
	s, client := setup(t, fake, baseTarget())
	ok, message := s.attempt(t.Context(), client, stored(t, s), "测试", false, shanghaiTime("2026-12-26 09:15"))
	if ok || fake.clicks != 1 || !strings.Contains(message, "没等到机器人确认") {
		t.Fatalf("ok=%v clicks=%d %q", ok, fake.clicks, message)
	}
	got := stored(t, s).State
	if got.ClickedKey != "10:0" || got.ShutdownAt != shanghaiTime("2026-12-26 10:00").UnixMilli() {
		t.Errorf("state %+v", got)
	}
	// 10 分钟内不再点同一个按钮；过了 10 分钟按钮还在，就再点一次。
	s.attempt(t.Context(), client, stored(t, s), "测试", false, shanghaiTime("2026-12-26 09:20"))
	if fake.clicks != 1 {
		t.Fatalf("re-clicked within 10 minutes: %d", fake.clicks)
	}
	s.attempt(t.Context(), client, stored(t, s), "测试", false, shanghaiTime("2026-12-26 09:26"))
	if fake.clicks != 2 {
		t.Fatalf("did not re-click after 10 minutes: %d", fake.clicks)
	}
}

// 上次点完没等到确认就重启了，其实机器人已经延长过：到点后先看对话，不再点。
func TestAttemptSeesExtensionAfterRestart(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{
		notice(10, "ct083 原到期 2026-12-26 10:00，已延长，新关机时间 2026-12-29 10:00", false),
	}}
	item := baseTarget()
	item.State = state{ShutdownAt: shanghaiTime("2026-12-26 10:00").UnixMilli(), NextClickAt: shanghaiTime("2026-12-26 09:15").UnixMilli()}
	s, client := setup(t, fake, item)
	ok, _ := s.attempt(t.Context(), client, stored(t, s), "自动", false, shanghaiTime("2026-12-26 09:20"))
	got := stored(t, s).State
	if !ok || fake.clicks != 0 || got.NextClickAt != shanghaiTime("2026-12-29 09:15").UnixMilli() {
		t.Fatalf("ok=%v clicks=%d state %+v", ok, fake.clicks, got)
	}
}

// 点按钮明确失败：不记成点过，下一分钟可以再试；已经过了关机时间就提醒一次。
func TestAttemptFailureRetriesAndNotifies(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{notice(10, "ct083 将于 2026-12-26 10:00 关机", true)}, clickErr: tgerr.New(400, "DATA_INVALID")}
	s, client := setup(t, fake, baseTarget())
	ok, message := s.attempt(t.Context(), client, stored(t, s), "自动", false, shanghaiTime("2026-12-26 10:05"))
	got := stored(t, s).State
	if ok || got.ClickedKey != "" || !strings.Contains(message, "点按钮失败") || strings.Contains(message, "DATA_INVALID:") {
		t.Fatalf("ok=%v %q state %+v", ok, message, got)
	}
	if len(fake.receipts) != 1 || !strings.Contains(fake.receipts[0], "还没成功") {
		t.Errorf("receipts %q", fake.receipts)
	}
	// 6 小时内不重复提醒。
	s.attempt(t.Context(), client, stored(t, s), "自动", false, shanghaiTime("2026-12-26 10:07"))
	if fake.clicks != 2 || len(fake.receipts) != 1 {
		t.Errorf("clicks %d receipts %q", fake.clicks, fake.receipts)
	}
}

// 后台：到点去点，一分钟内不重复尝试；关了的目标不管。
func TestTick(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{notice(10, "ct083 将于 2026-12-26 10:00 关机", true)}}
	item := baseTarget()
	item.State = state{ShutdownAt: shanghaiTime("2026-12-26 10:00").UnixMilli(), NextClickAt: shanghaiTime("2026-12-26 09:15").UnixMilli(),
		LastScanAt: shanghaiTime("2026-12-26 09:10").UnixMilli()}
	s, client := setup(t, fake, item)
	s.tick(t.Context(), client, shanghaiTime("2026-12-26 09:14"))
	if fake.clicks != 0 {
		t.Fatal("clicked before due")
	}
	s.tick(t.Context(), client, shanghaiTime("2026-12-26 09:15"))
	s.tick(t.Context(), client, shanghaiTime("2026-12-26 09:15").Add(30*time.Second))
	if fake.clicks != 1 {
		t.Fatalf("clicks %d", fake.clicks)
	}
	if err := s.store.Update(func(doc *document) error { doc.Targets[0].Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	s.tick(t.Context(), client, shanghaiTime("2026-12-26 09:40"))
	if fake.clicks != 1 {
		t.Fatalf("disabled target clicked: %d", fake.clicks)
	}
}

// 记下的机器人在缓存里查不到、按用户名重新解析出来是别的账号：不认，也不点。
func TestPeerRejectsReassignedUsername(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{notice(10, "ct083 将于 2026-12-26 10:00 关机", true)}}
	item := baseTarget()
	item.ChatID = "99"
	s, client := setup(t, fake, item)
	ok, message := s.attempt(t.Context(), client, stored(t, s), "自动", false, shanghaiTime("2026-12-26 09:15"))
	if ok || fake.clicks != 0 || !strings.Contains(message, "不是添加时的那个机器人") {
		t.Fatalf("ok=%v clicks=%d %q", ok, fake.clicks, message)
	}
	if got := stored(t, s).ChatID; got != "99" {
		t.Errorf("chat id overwritten: %q", got)
	}
}

// 机器人只弹了「成功」、没说新的关机时间：按时长推算；之后扫描看到的旧通知不能把它改回去。
func TestFallbackShutdownSurvivesStaleNotice(t *testing.T) {
	fake := &fakeTelegram{messages: []*tg.Message{notice(10, "ct083 将于 2026-12-26 10:00 关机", true)}, answer: "成功"}
	s, client := setup(t, fake, baseTarget())
	if ok, message := s.attempt(t.Context(), client, stored(t, s), "自动", false, shanghaiTime("2026-12-26 09:15")); !ok {
		t.Fatalf("attempt failed: %q", message)
	}
	want := shanghaiTime("2026-12-29 09:15").UnixMilli()
	if got := stored(t, s).State; got.ShutdownAt != want {
		t.Fatalf("fallback shutdown %v", time.UnixMilli(got.ShutdownAt))
	}
	s.scan(t.Context(), client, stored(t, s), "定期扫描", shanghaiTime("2026-12-26 09:30"))
	got := stored(t, s).State
	if got.ShutdownAt != want || got.NextClickAt != shanghaiTime("2026-12-29 08:30").UnixMilli() {
		t.Fatalf("stale notice rolled back: shutdown %v next %v", time.UnixMilli(got.ShutdownAt), time.UnixMilli(got.NextClickAt))
	}
	s.tick(t.Context(), client, shanghaiTime("2026-12-26 09:40"))
	if fake.clicks != 1 {
		t.Fatalf("clicked again right after success: %d", fake.clicks)
	}
}
