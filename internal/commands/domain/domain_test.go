package domain

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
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

func TestParseDate(t *testing.T) {
	for text, want := range map[string]string{
		"2027-09-30": "2027-09-30", "2027/9/3": "2027-09-03", "2027.12.30": "2027-12-30", "19/12/2027": "2027-12-19",
		"2027-02-30": "", "2027-13-01": "", "27-9-30": "", "abc": "",
	} {
		got, ok := parseDate(text)
		if got != want || ok != (want != "") {
			t.Errorf("parseDate(%q) = %q %v, want %q", text, got, ok, want)
		}
	}
}

// 2 月 29 日延一年落在 2 月 28 日；其他日子就是同月同日。
func TestAddYear(t *testing.T) {
	for date, want := range map[string]string{"2028-02-29": "2029-02-28", "2027-09-30": "2028-09-30", "2027-12-31": "2028-12-31"} {
		if got := addYear(date); got != want {
			t.Errorf("addYear(%s) = %s, want %s", date, got, want)
		}
	}
}

func TestCleanDomainAndOfficial(t *testing.T) {
	for text, want := range map[string]string{
		"XXX.pp.ua": "xxx.pp.ua", "https://abc.dpdns.org/path?q=1": "abc.dpdns.org", ".a.qzz.io.": "a.qzz.io",
		"nodot": "", "a..b": "", "a_b.com": "",
	} {
		got, ok := cleanDomain(text)
		if got != want || ok != (want != "") {
			t.Errorf("cleanDomain(%q) = %q %v", text, got, ok)
		}
	}
	custom := map[string]string{".in": "https://short.example", ".indevs.in": "https://mine.example"}
	if got := inferOfficial("a.indevs.in", custom); got != "https://mine.example" {
		t.Errorf("longest custom suffix should win, got %q", got)
	}
	if got := inferOfficial("a.pp.ua", nil); got != "https://nic.pp.ua" {
		t.Errorf("builtin pp.ua: %q", got)
	}
	if got := inferOfficial("a.example.com", nil); got != "" {
		t.Errorf("unknown suffix: %q", got)
	}
	if suffix, ok := cleanSuffix("*.Indevs.in"); !ok || suffix != ".indevs.in" {
		t.Errorf("cleanSuffix: %q %v", suffix, ok)
	}
}

// 批量导入：账号头行管后面几行，行内的官网、邮箱、行尾提前天数优先，没到期日的跳过，重复的只认一次。
func TestParseImport(t *testing.T) {
	body := strings.Join([]string{
		"a@example.com",
		"1. one.dpdns.org 2027-04-01",
		"two.qzz.io 剩 30 天",
		"b@example.com：",
		"three.pp.ua 2027/5/9 https://nic.pp.ua 90",
		"four.pp.ua",
		"one.dpdns.org 2028-01-01",
		"five.pp.ua 2027-06-01 c@example.com",
	}, "\n")
	entries, skipped := parseImport(body, importDefaults{official: "https://dash.example", early: defaultEarly}, "2026-12-25")
	got := make([]string, len(entries))
	for index, entry := range entries {
		got[index] = strings.Join([]string{entry.Domain, entry.Expiry, entry.Official, entry.Account, strconv.Itoa(entry.Early)}, " ")
	}
	want := []string{
		"one.dpdns.org 2027-04-01 https://dash.example a@example.com 120",
		"two.qzz.io 2027-01-24 https://dash.example a@example.com 120",
		"three.pp.ua 2027-05-09 https://nic.pp.ua b@example.com 90",
		"five.pp.ua 2027-06-01 https://dash.example c@example.com 120",
	}
	if !slices.Equal(got, want) {
		t.Errorf("entries:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !slices.Equal(skipped, []string{"four.pp.ua"}) {
		t.Errorf("skipped %q", skipped)
	}
}

// 重复 add 是更新：编号不变，没写的字段沿用；新的按最大编号加一，删了不补位。
func TestUpsertKeepsIDAndFields(t *testing.T) {
	doc := document{Domains: []record{{ID: 1, Domain: "a.pp.ua", Expiry: "2027-01-01", Early: 90, Account: "x"}, {ID: 5, Domain: "b.pp.ua"}}}
	updated, created := doc.upsert(record{Domain: "a.pp.ua", Expiry: "2028-01-01", Early: defaultEarly}, false, false, false)
	if created || updated.ID != 1 || updated.Early != 90 || updated.Account != "x" || updated.Expiry != "2028-01-01" {
		t.Errorf("update: %+v created=%v", updated, created)
	}
	added, created := doc.upsert(record{Domain: "c.pp.ua", Expiry: "2028-01-01", Early: defaultEarly}, false, false, false)
	if !created || added.ID != 6 || added.Official != "https://nic.pp.ua" {
		t.Errorf("add: %+v created=%v", added, created)
	}
}

// 可续期的每天都提醒；过期的只提醒一次，改了到期日再过期又会提醒。
func TestDue(t *testing.T) {
	day := "2026-12-25"
	cases := []struct {
		item record
		want bool
	}{
		{record{Expiry: "2027-06-01", Early: 120}, false},
		{record{Expiry: "2027-04-24", Early: 120}, true},
		{record{Expiry: "2026-12-25", Early: 120}, true},
		{record{Expiry: "2026-12-01", Early: 120}, true},
		{record{Expiry: "2026-12-01", Early: 120, ExpiredNotice: "2026-12-01"}, false},
		{record{Expiry: "2026-12-01", Early: 120, ExpiredNotice: "2025-12-01"}, true},
	}
	for _, item := range cases {
		if got := item.item.due(day); got != item.want {
			t.Errorf("%+v due=%v, want %v", item.item, got, item.want)
		}
	}
}

// fakeTelegram 只接发消息；fail 为真时发送失败。
type fakeTelegram struct {
	mu   sync.Mutex
	sent []string
	fail bool
}

func (f *fakeTelegram) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	request, ok := input.(*tg.MessagesSendMessageRequest)
	if !ok {
		return tgerr.New(400, "UNEXPECTED_REQUEST")
	}
	if f.fail {
		return tgerr.New(400, "CHAT_WRITE_FORBIDDEN")
	}
	f.sent = append(f.sent, request.Message)
	var buffer bin.Buffer
	if err := (&tg.UpdateShortSentMessage{ID: len(f.sent), Date: int(time.Now().Unix())}).Encode(&buffer); err != nil {
		return err
	}
	return output.Decode(&buffer)
}

func testService(t *testing.T, doc document) (*service, *fakeTelegram, *bot.Client) {
	t.Helper()
	saved := store.New(filepath.Join(t.TempDir(), "domain.json"), defaults)
	if err := saved.Update(func(value *document) error { *value = doc; return nil }); err != nil {
		t.Fatal(err)
	}
	fake := &fakeTelegram{}
	peers := bot.NewPeerCache()
	peers.SetSelf(1)
	client := bot.FromAPI(tg.NewClient(fake), peers, &tg.User{ID: 1}, slog.New(slog.DiscardHandler))
	return &service{store: saved}, fake, client
}

func at(clock string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04", clock, shanghai)
	if err != nil {
		panic(err)
	}
	return parsed
}

// 12:30 前不查；之后查一次，发到收藏夹，过期的记下已提醒；同一天不再查；第二天可续的照样提醒。
func TestCheckSendsOncePerDay(t *testing.T) {
	s, fake, client := testService(t, document{Domains: []record{
		{ID: 1, Domain: "soon.pp.ua", Expiry: "2027-02-01", Early: 120},
		{ID: 2, Domain: "gone.pp.ua", Expiry: "2026-12-01", Early: 120},
		{ID: 3, Domain: "later.pp.ua", Expiry: "2028-01-01", Early: 120},
	}})
	s.check(t.Context(), client, at("2026-12-25 12:29"))
	if len(fake.sent) != 0 {
		t.Fatalf("checked before 12:30: %q", fake.sent)
	}
	s.check(t.Context(), client, at("2026-12-25 15:00"))
	s.check(t.Context(), client, at("2026-12-25 15:01"))
	if len(fake.sent) != 1 || !strings.Contains(fake.sent[0], "soon.pp.ua") || !strings.Contains(fake.sent[0], "gone.pp.ua") ||
		strings.Contains(fake.sent[0], "later.pp.ua") {
		t.Fatalf("sent %q", fake.sent)
	}
	doc, _ := s.store.Read()
	if doc.LastCheckDate != "2026-12-25" || doc.Domains[1].ExpiredNotice != "2026-12-01" || doc.Domains[0].ExpiredNotice != "" {
		t.Fatalf("after check: %+v", doc)
	}
	s.check(t.Context(), client, at("2026-12-26 12:30"))
	if len(fake.sent) != 2 || !strings.Contains(fake.sent[1], "soon.pp.ua") || strings.Contains(fake.sent[1], "gone.pp.ua") {
		t.Fatalf("second day sent %q", fake.sent)
	}
}

// 发不出去不记已检查，30 分钟后再试；关了提醒就只记已检查，不标记过期提醒。
func TestCheckRetriesAndOff(t *testing.T) {
	s, fake, client := testService(t, document{Domains: []record{{ID: 1, Domain: "gone.pp.ua", Expiry: "2026-12-01", Early: 120}}})
	fake.fail = true
	s.check(t.Context(), client, at("2026-12-25 12:30"))
	if doc, _ := s.store.Read(); doc.LastCheckDate != "" {
		t.Fatalf("failed send recorded the day: %+v", doc)
	}
	fake.fail = false
	s.check(t.Context(), client, at("2026-12-25 12:45"))
	if len(fake.sent) != 0 {
		t.Fatal("retried before 30 minutes")
	}
	s.check(t.Context(), client, at("2026-12-25 13:01"))
	if len(fake.sent) != 1 {
		t.Fatalf("did not retry: %q", fake.sent)
	}

	off, offFake, offClient := testService(t, document{ReceiptTo: "off", Domains: []record{{ID: 1, Domain: "gone.pp.ua", Expiry: "2026-12-01", Early: 120}}})
	off.check(t.Context(), offClient, at("2026-12-25 12:30"))
	doc, _ := off.store.Read()
	if len(offFake.sent) != 0 || doc.LastCheckDate != "2026-12-25" || doc.Domains[0].ExpiredNotice != "" {
		t.Fatalf("off: sent %q doc %+v", offFake.sent, doc)
	}
}

// 列表按官网分组：组按编号最小的那条排，没填官网的放最后，组内按编号。
func TestSortForDisplay(t *testing.T) {
	all := []record{
		{ID: 3, Domain: "c", Official: "https://b.example"},
		{ID: 1, Domain: "a", Official: "https://a.example"},
		{ID: 2, Domain: "b"},
		{ID: 4, Domain: "d", Official: "https://a.example"},
	}
	var got []string
	for _, item := range sortForDisplay(all, all) {
		got = append(got, item.Domain)
	}
	if !slices.Equal(got, []string{"a", "d", "c", "b"}) {
		t.Errorf("order %v", got)
	}
}

// 同一个到期日重复导入还算提醒过；改注册日就是把到期日改成一年后。
func TestReimportAndEditDate(t *testing.T) {
	doc := document{Domains: []record{{ID: 1, Domain: "a.pp.ua", Expiry: "2026-12-01", Early: 120, ExpiredNotice: "2026-12-01"}}}
	same, _ := doc.upsert(record{Domain: "a.pp.ua", Expiry: "2026-12-01", Early: defaultEarly}, false, false, false)
	if same.ExpiredNotice != "2026-12-01" {
		t.Errorf("same expiry lost the notice: %+v", same)
	}
	renewed, _ := doc.upsert(record{Domain: "a.pp.ua", Expiry: "2027-12-01", Early: defaultEarly}, false, false, false)
	if renewed.ExpiredNotice != "" {
		t.Errorf("new expiry kept the old notice: %+v", renewed)
	}
	apply, err := editor("date", "2026/10/1")
	if err != nil {
		t.Fatal(err)
	}
	item := record{Expiry: "2026-12-01"}
	apply(&item)
	if item.Expiry != "2027-10-01" || item.registered() != "2026-10-01" {
		t.Errorf("edit date: expiry %s registered %s", item.Expiry, item.registered())
	}
}
