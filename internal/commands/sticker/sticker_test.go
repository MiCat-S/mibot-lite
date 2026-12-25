package sticker

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
	"github.com/MiCat-S/mibot-lite/internal/store"
)

// packs 是一个只懂三个贴纸接口的假 Telegram：包名 → 已有张数，capacity 张就满。
type packs struct {
	// fullCode 是包满时回的错误码，默认 STICKERS_TOO_MUCH。
	fullCode string
	count    map[string]int
	capacity int
	notMine  map[string]bool
	// rejected 是 Telegram 不收的链接名：新建和 checkShortName 都报名字无效。
	rejected map[string]bool
	// titles 是自己的包的标题（链接名 → 标题），没写的标题就是链接名。
	titles map[string]string
	calls  []string
}

func (p *packs) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	respond := func(name string) error {
		var buffer bin.Buffer
		value := &tg.MessagesStickerSet{Set: tg.StickerSet{ShortName: name, Count: p.count[name]}}
		if err := value.Encode(&buffer); err != nil {
			return err
		}
		return output.Decode(&buffer)
	}
	switch request := input.(type) {
	case *tg.MessagesGetStickerSetRequest:
		name := request.Stickerset.(*tg.InputStickerSetShortName).ShortName
		p.calls = append(p.calls, "get "+name)
		if _, ok := p.count[name]; !ok {
			return tgerr.New(400, "STICKERSET_INVALID")
		}
		return respond(name)
	case *tg.StickersAddStickerToSetRequest:
		name := request.Stickerset.(*tg.InputStickerSetShortName).ShortName
		p.calls = append(p.calls, "add "+name+" "+request.Sticker.Emoji)
		if p.notMine[name] {
			return tgerr.New(400, "STICKERSET_INVALID")
		}
		if p.count[name] >= p.capacity {
			if p.fullCode != "" {
				return tgerr.New(400, p.fullCode)
			}
			return tgerr.New(400, "STICKERS_TOO_MUCH")
		}
		p.count[name]++
		return respond(name)
	case *tg.MessagesGetMyStickersRequest:
		p.calls = append(p.calls, "mine")
		var sets []tg.StickerSetCoveredClass
		names := make([]string, 0, len(p.count))
		for name := range p.count {
			if !p.notMine[name] {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		for _, name := range names {
			title := p.titles[name]
			if title == "" {
				title = name
			}
			sets = append(sets, &tg.StickerSetNoCovered{Set: tg.StickerSet{ShortName: name, Title: title}})
		}
		var buffer bin.Buffer
		if err := (&tg.MessagesMyStickers{Count: len(sets), Sets: sets}).Encode(&buffer); err != nil {
			return err
		}
		return output.Decode(&buffer)
	case *tg.StickersCheckShortNameRequest:
		p.calls = append(p.calls, "check "+request.ShortName)
		if p.rejected[request.ShortName] {
			return tgerr.New(400, "SHORT_NAME_INVALID")
		}
		if _, taken := p.count[request.ShortName]; taken {
			return tgerr.New(400, "SHORT_NAME_OCCUPIED")
		}
		var buffer bin.Buffer
		if err := (&tg.BoolTrue{}).Encode(&buffer); err != nil {
			return err
		}
		return output.Decode(&buffer)
	case *tg.StickersCreateStickerSetRequest:
		p.calls = append(p.calls, fmt.Sprintf("create %s %q", request.ShortName, request.Title))
		if p.rejected[request.ShortName] {
			return tgerr.New(400, "PACK_SHORT_NAME_INVALID")
		}
		p.count[request.ShortName] = 1
		return respond(request.ShortName)
	}
	return fmt.Errorf("假 Telegram 不认识 %T", input)
}

func client(p *packs, username string) *bot.Client {
	peers := bot.NewPeerCache()
	peers.SetSelf(1)
	self := &tg.User{ID: 1, Self: true, Username: username}
	return bot.FromAPI(tg.NewClient(p), peers, self, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func staticSticker() *found {
	return &found{document: &tg.InputDocument{ID: 9}, emoji: "😺", kind: staticKind}
}

func TestSaveFindsOrCreatesAPack(t *testing.T) {
	for _, c := range []struct {
		name     string
		existing map[string]int
		notMine  map[string]bool
		username string
		target   string
		sticker  *found
		wantPack string
		created  bool
		failure  string
		calls    []string
	}{
		{name: "没有包就新建第一个", username: "cat", sticker: staticSticker(),
			wantPack: "cat_static_1", created: true,
			calls: []string{"get cat_static_1", `create cat_static_1 "@cat 的收藏（静态）"`}},
		{name: "满了换下一个", username: "cat", existing: map[string]int{"cat_static_1": 3, "cat_static_2": 1}, sticker: staticSticker(),
			wantPack: "cat_static_2",
			calls:    []string{"get cat_static_1", "add cat_static_1 😺", "get cat_static_2", "add cat_static_2 😺"}},
		{name: "视频贴纸进视频包", username: "cat", sticker: &found{document: &tg.InputDocument{ID: 9}, emoji: "🎬", kind: videoKind},
			wantPack: "cat_video_1", created: true,
			calls: []string{"get cat_video_1", `create cat_video_1 "@cat 的收藏（视频）"`}},
		{name: "指定的包存在就加进去", username: "cat", target: "Mine", existing: map[string]int{"Mine": 1}, sticker: staticSticker(),
			wantPack: "Mine", calls: []string{"get Mine", "add Mine 😺"}},
		{name: "指定的包不存在就新建", username: "", target: "Mine", sticker: staticSticker(),
			wantPack: "Mine", created: true, calls: []string{"get Mine", `create Mine "Mine"`}},
		{name: "指定的包满了直接报满", username: "cat", target: "Mine", existing: map[string]int{"Mine": 3}, sticker: staticSticker(),
			failure: "贴纸包已满", calls: []string{"get Mine", "add Mine 😺"}},
		{name: "别人的包", username: "cat", target: "Theirs", existing: map[string]int{"Theirs": 1}, notMine: map[string]bool{"Theirs": true},
			sticker: staticSticker(), failure: "不是你建的", calls: []string{"get Theirs", "add Theirs 😺"}},
		{name: "没用户名又没指定包", username: "", sticker: staticSticker(), failure: "没有用户名"},
	} {
		fake := &packs{count: map[string]int{}, capacity: 3, notMine: c.notMine}
		for name, count := range c.existing {
			fake.count[name] = count
		}
		pack, created, err := save(context.Background(), client(fake, c.username), ".", Pack{Name: c.target}, c.sticker)
		err = Explain(err)
		if c.failure != "" {
			text, _ := kit.IsUserError(err)
			if !strings.Contains(text, c.failure) {
				t.Errorf("%s：错误是 %v，应含 %q", c.name, err, c.failure)
			}
		} else if err != nil || pack.Name != c.wantPack || created != c.created {
			t.Errorf("%s：得到 %q created=%v err=%v，应为 %q created=%v", c.name, pack.Name, created, err, c.wantPack, c.created)
		}
		if !slices.Equal(fake.calls, c.calls) {
			t.Errorf("%s：请求\n  %s\n应为\n  %s", c.name, strings.Join(fake.calls, "\n  "), strings.Join(c.calls, "\n  "))
		}
	}
}

// 文档里另一个表示「满了」的错误码也要能换到下一个包。
func TestSaveSkipsFullPackWithEitherCode(t *testing.T) {
	fake := &packs{fullCode: "STICKERPACK_STICKERS_TOO_MUCH", capacity: 3, count: map[string]int{"cat_static_1": 3}}
	pack, created, err := save(context.Background(), client(fake, "cat"), ".", Pack{}, staticSticker())
	if err != nil || pack.Name != "cat_static_2" || !created {
		t.Errorf("得到 %q created=%v err=%v，应新建 cat_static_2", pack.Name, created, err)
	}
}

func TestStickerOf(t *testing.T) {
	message := func(mime, alt string, sticker bool) *tg.Message {
		attributes := []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "x"}}
		if sticker {
			attributes = append(attributes, &tg.DocumentAttributeSticker{Alt: alt, Stickerset: &tg.InputStickerSetEmpty{}})
		}
		value := &tg.Message{ID: 1}
		value.SetMedia(&tg.MessageMediaDocument{Document: &tg.Document{ID: 5, AccessHash: 6, MimeType: mime, Attributes: attributes}})
		return value
	}
	for _, c := range []struct {
		mime string
		kind kind
	}{{"image/webp", staticKind}, {"application/x-tgsticker", animatedKind}, {"video/webm", videoKind}} {
		got, ok := stickerOf(message(c.mime, "🐱", true))
		if !ok || got.kind != c.kind || got.emoji != "🐱" || got.document.ID != 5 {
			t.Errorf("%s：%+v %v", c.mime, got, ok)
		}
	}
	if got, ok := stickerOf(message("image/webp", "", true)); !ok || !slices.Contains(fallbackEmojis, got.emoji) {
		t.Errorf("没带 emoji 时应随机配一个，得到 %+v", got)
	}
	if _, ok := stickerOf(message("image/png", "", false)); ok {
		t.Error("普通图片文件不是贴纸")
	}
	if _, ok := stickerOf(&tg.Message{ID: 1}); ok {
		t.Error("没有媒体的消息不是贴纸")
	}
}

func TestValidTitle(t *testing.T) {
	for _, good := range []string{"男人", "man", "我的 收藏", strings.Repeat("猫", 64)} {
		if !ValidTitle(good) {
			t.Errorf("%q 应该合法", good)
		}
	}
	for _, bad := range []string{"", "  ", strings.Repeat("猫", 65)} {
		if ValidTitle(bad) {
			t.Errorf("%q 应该不合法", bad)
		}
	}
}

// 固定随机链接名，依次给出 names 里的值。
func fixedNames(t *testing.T, names ...string) {
	t.Helper()
	old := randomLetters
	index := 0
	randomLetters = func(int) string {
		name := names[min(index, len(names)-1)]
		index++
		return name
	}
	t.Cleanup(func() { randomLetters = old })
}

// 用户写的是标题：自己已有这个标题的包就用它（不分大小写）；没有就随机起链接名，被占了换一个。
func TestFindOrPlan(t *testing.T) {
	fixedNames(t, "taken", "qwerty")
	fake := &packs{count: map[string]int{"abcdef": 3, "taken": 1}, capacity: 120, titles: map[string]string{"abcdef": "男人"},
		notMine: map[string]bool{"taken": true}}
	api := client(fake, "cat").API()
	if pack, err := FindOrPlan(context.Background(), api, "男人"); err != nil || pack != (Pack{Name: "abcdef", Title: "男人", Exists: true}) {
		t.Errorf("existing title: %+v %v", pack, err)
	}
	pack, err := FindOrPlan(context.Background(), api, "猫猫")
	if err != nil || pack != (Pack{Name: "qwerty", Title: "猫猫"}) {
		t.Errorf("new title: %+v %v", pack, err)
	}
	if !slices.Contains(fake.calls, "check taken") || !slices.Contains(fake.calls, "check qwerty") {
		t.Errorf("did not retry an occupied random name: %q", fake.calls)
	}
	if got := randomLettersDefault(); len(got) != nameLength || strings.Trim(got, "abcdefghijklmnopqrstuvwxyz") != "" {
		t.Errorf("random name %q is not %d lowercase letters", got, nameLength)
	}
}

// 旧设置把用户写的 man 直接当了链接名，Telegram 不收：改成拿 man 当标题、随机起链接名，存回设置后存进去。
func TestSaveDefaultMigratesLegacyName(t *testing.T) {
	fixedNames(t, "zxcvbn")
	fake := &packs{count: map[string]int{}, capacity: 120, rejected: map[string]bool{"man": true}}
	saved := store.New(filepath.Join(t.TempDir(), "sticker.json"), func() settings { return settings{DefaultPack: "man"} })
	pack, created, err := saveDefault(context.Background(), client(fake, "cat"), ".", saved, settings{DefaultPack: "man"}, staticSticker())
	if err != nil || !created || pack != (Pack{Name: "zxcvbn", Title: "man"}) {
		t.Fatalf("got %+v created=%v err=%v", pack, created, err)
	}
	current, _ := saved.Read()
	if current != (settings{DefaultPack: "zxcvbn", DefaultTitle: "man"}) {
		t.Errorf("settings not migrated: %+v", current)
	}
	if !slices.Contains(fake.calls, `create zxcvbn "man"`) {
		t.Errorf("calls %q", fake.calls)
	}
}

// to 标题：已有的包满了要把「已满」报出来；没有这个标题就新建一个，链接随机起。
func TestSaveTitled(t *testing.T) {
	fixedNames(t, "plmokn")
	fake := &packs{count: map[string]int{"abcdef": 3}, capacity: 3, titles: map[string]string{"abcdef": "满了"}}
	_, _, err := saveTitled(context.Background(), client(fake, "cat"), ".", "满了", staticSticker())
	if text, _ := kit.IsUserError(err); text != "贴纸包已满" {
		t.Errorf("full pack: %v", err)
	}
	pack, created, err := saveTitled(context.Background(), client(fake, "cat"), ".", "新的", staticSticker())
	if err != nil || !created || pack != (Pack{Name: "plmokn", Title: "新的"}) {
		t.Errorf("new pack: %+v created=%v err=%v", pack, created, err)
	}
}

// 等 Telegram 的时候默认包被别人改了：迁移不覆盖新设置。
func TestSaveDefaultMigrationKeepsNewerSetting(t *testing.T) {
	fixedNames(t, "zxcvbn")
	fake := &packs{count: map[string]int{}, capacity: 120, rejected: map[string]bool{"man": true}}
	saved := store.New(filepath.Join(t.TempDir(), "sticker.json"), func() settings { return settings{} })
	newer := settings{DefaultPack: "qazwsx", DefaultTitle: "新的"}
	if err := saved.Update(func(value *settings) error { *value = newer; return nil }); err != nil {
		t.Fatal(err)
	}
	_, _, err := saveDefault(context.Background(), client(fake, "cat"), ".", saved, settings{DefaultPack: "man"}, staticSticker())
	if text, _ := kit.IsUserError(err); !strings.Contains(text, "刚被改过") {
		t.Errorf("err %v", err)
	}
	if current, _ := saved.Read(); current != newer {
		t.Errorf("newer setting overwritten: %+v", current)
	}
}

// 旧设置只有链接名、包已经在：提示里显示链接名，不显示编出来的标题。
func TestLegacyExistingPackLabel(t *testing.T) {
	fake := &packs{count: map[string]int{"mypack": 1}, capacity: 120}
	pack, created, err := save(context.Background(), client(fake, "cat"), ".", Pack{Name: "mypack"}, staticSticker())
	if err != nil || created || pack.Title != "" || !strings.Contains(pack.label(), ">mypack<") {
		t.Errorf("pack %+v created=%v err=%v label %s", pack, created, err, pack.label())
	}
}
