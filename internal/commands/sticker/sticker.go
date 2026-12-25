// Package sticker 实现 .sticker：把别人的贴纸存进自己的贴纸包。
//
// MiBox 的同名插件新建贴纸包走接口，往已有的包里加贴纸却是模拟私聊 @Stickers
// 机器人：发 /addsticker、包名、转发贴纸、emoji、/done，每步之间干等一两秒，
// 再靠匹配机器人回复里的英文句子判断成没成功。这里全部改用接口
// （stickers.addStickerToSet），不跟机器人对话，也不在你和它的聊天里留下记录。
package sticker

import (
	"context"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/MiCat-S/mibot-lite/internal/app"
	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
	"github.com/MiCat-S/mibot-lite/internal/store"
)

// settings 存在 data/sticker.json，字段名照 MiBox，--import-mibox 原样搬过来就能用。
type settings struct {
	// DefaultPack 是默认包的链接名。
	DefaultPack string `json:"sticker_default_pack,omitempty"`
	// DefaultTitle 是默认包的标题，新建时用；MiBox 和旧版本没有这一项，那时用户写的名字直接当了链接名。
	DefaultTitle string `json:"sticker_default_title,omitempty"`
}

// fallbackEmojis 在贴纸没带 emoji 时随机挑一个，贴纸包里每张贴纸都得有。
var fallbackEmojis = []string{"😀", "😁", "😂", "🤣", "😊", "😇", "🙂", "😉", "😋", "😎", "😍", "😘", "😜", "🤗", "🤔", "😴", "😌", "😅", "😆", "😄"}

// autoPacks 是自动命名时最多试到第几个包。
const autoPacks = 50

// kind 是贴纸的格式，自动命名的包按格式分开，和 MiBox 的命名一致，
// 用 MiBox 存过贴纸的人会接着往原来的包里存。
type kind struct{ suffix, label string }

var (
	staticKind   = kind{"_static", "静态"}
	animatedKind = kind{"_animated", "动态"}
	videoKind    = kind{"_video", "视频"}
)

// found 是被回复的那张贴纸。
type found struct {
	document *tg.InputDocument
	emoji    string
	kind     kind
}

// 贴纸包有两个名字：标题，就是显示出来的那个，能写中文；链接名（short name），就是地址
// t.me/addstickers/ 后面那段，全 Telegram 唯一。用户写的一律当标题，链接名由程序随机起：
// 用户随手写的名字（比如 man）当链接名，多半已被别人占用或者 Telegram 不收。
// 单张贴纸没有名字，只配一个 emoji。

// TitleRule 是标题不合规时的说明。
const TitleRule = "贴纸包标题不能为空，最长 64 个字"

// rejectedName 是 Telegram 不接受某个链接名时的说明：符合文档写的规则也可能被拒，文档没写原因。
const rejectedName = "Telegram 不接受这个贴纸包链接名，可能是太短或者是保留的词"

// nameLength 是随机链接名的长度，全是小写英文字母。
const nameLength = 6

// ValidTitle 检查用户写的贴纸包标题。
func ValidTitle(title string) bool {
	title = strings.TrimSpace(title)
	return title != "" && utf8.RuneCountInString(title) <= 64
}

// randomLetters 生成 nameLength 个随机小写英文字母；测试里换成固定的。
var randomLetters = func(int) string { return randomLettersDefault() }

func randomLettersDefault() string {
	letters := make([]byte, nameLength)
	for index := range letters {
		letters[index] = byte('a' + rand.IntN(26))
	}
	return string(letters)
}

// Pack 是要往里存贴纸的包。
type Pack struct {
	// Name 是链接名，Title 是标题。
	Name, Title string
	// Exists 表示已经建好了；没建好的第一次往里存时新建。
	Exists bool
}

// label 是包在提示里的样子：标题（没有就用链接名），点开是贴纸包。
func (p Pack) label() string {
	text := p.Title
	if text == "" {
		text = p.Name
	}
	return `<a href="https://t.me/addstickers/` + command.Escape(p.Name) + `">` + command.Escape(text) + `</a>`
}

// FindOrPlan 把用户写的标题变成要用的包：自己已有标题一样的包（不分大小写）就用它；
// 没有就准备一个新的，链接名随机起，第一次往里存贴纸时才真的新建。
func FindOrPlan(ctx context.Context, api *tg.Client, title string) (Pack, error) {
	title = strings.TrimSpace(title)
	owned, err := ownedPacks(ctx, api)
	if err != nil {
		return Pack{}, err
	}
	for _, set := range owned {
		if strings.EqualFold(set.Title, title) {
			return Pack{Name: set.ShortName, Title: set.Title, Exists: true}, nil
		}
	}
	name, err := randomName(ctx, api)
	if err != nil {
		return Pack{}, err
	}
	return Pack{Name: name, Title: title}, nil
}

// ownedPacks 列出账号自己建的贴纸包。
func ownedPacks(ctx context.Context, api *tg.Client) ([]tg.StickerSet, error) {
	var sets []tg.StickerSet
	var offset int64
	for {
		result, err := api.MessagesGetMyStickers(ctx, &tg.MessagesGetMyStickersRequest{OffsetID: offset, Limit: 100})
		if err != nil {
			return nil, err
		}
		for _, covered := range result.Sets {
			sets = append(sets, covered.GetSet())
		}
		if len(result.Sets) == 0 || len(sets) >= result.Count {
			return sets, nil
		}
		offset = result.Sets[len(result.Sets)-1].GetSet().ID
	}
}

// randomName 随机起一个没人用的链接名，用之前问 Telegram 能不能用，被占了就换一个。
func randomName(ctx context.Context, api *tg.Client) (string, error) {
	for attempt := 0; attempt < 5; attempt++ {
		name := randomLetters(nameLength)
		available, err := api.StickersCheckShortName(ctx, name)
		if tgerr.Is(err, "SHORT_NAME_OCCUPIED") || err == nil && !available {
			continue
		}
		if err != nil {
			return "", Explain(err)
		}
		return name, nil
	}
	return "", kit.Fail("随机起的贴纸包链接名都被占用了，稍后再试")
}

// stickerOf 从被回复的消息里取出贴纸；不是贴纸就返回 false。
func stickerOf(message *tg.Message) (*found, bool) {
	content, ok := message.GetMedia()
	if !ok {
		return nil, false
	}
	media, ok := content.(*tg.MessageMediaDocument)
	if !ok {
		return nil, false
	}
	raw, ok := media.Document.(*tg.Document)
	if !ok {
		return nil, false
	}
	document := &tg.InputDocument{ID: raw.ID, AccessHash: raw.AccessHash, FileReference: raw.FileReference}
	var attribute *tg.DocumentAttributeSticker
	for _, value := range raw.Attributes {
		if sticker, ok := value.(*tg.DocumentAttributeSticker); ok {
			attribute = sticker
		}
	}
	if attribute == nil {
		return nil, false
	}
	result := &found{document: document, emoji: strings.TrimSpace(attribute.Alt), kind: staticKind}
	if result.emoji == "" {
		result.emoji = fallbackEmojis[rand.IntN(len(fallbackEmojis))]
	}
	switch raw.MimeType {
	case "application/x-tgsticker":
		result.kind = animatedKind
	case "video/webm":
		result.kind = videoKind
	}
	return result, true
}

// ownUsername 是账号的用户名，自动命名贴纸包要用；没有就返回空。
func ownUsername(self *tg.User) string {
	if self.Username != "" {
		return self.Username
	}
	for _, name := range self.Usernames {
		if name.Active {
			return name.Username
		}
	}
	return ""
}

// Explain 把贴纸相关的接口错误翻成看得懂的话；认不出的原样返回。
func Explain(err error) error {
	for code, text := range map[string]string{
		"STICKERS_TOO_MUCH":             "贴纸包已满",
		"STICKERPACK_STICKERS_TOO_MUCH": "贴纸包已满",
		"STICKER_VIDEO_LONG":            "视频贴纸不能超过 3 秒",
		"STICKER_PNG_DIMENSIONS":        "静态贴纸要有一边正好 512 像素",
		"STICKERSET_INVALID":            "这个链接名的贴纸包不存在、已被别人占用，或者不是你建的",
		"SHORTNAME_OCCUPY_FAILED":       "贴纸包链接名已被占用",
		"STICKER_EMOJI_INVALID":         "这张贴纸的 emoji 无效",
		"PACK_SHORT_NAME_INVALID":       rejectedName,
		"PACK_SHORT_NAME_OCCUPIED":      "贴纸包链接名已被占用",
		"SHORT_NAME_INVALID":            rejectedName,
		"SHORT_NAME_OCCUPIED":           "贴纸包链接名已被占用",
	} {
		if tgerr.Is(err, code) {
			return kit.Fail(text)
		}
	}
	if wait, ok := bot.FloodWait(err); ok {
		return kit.Failf("请求太频繁，%d 秒后再试", int(wait.Seconds()))
	}
	return err
}

// full 判断错误是不是「包满了」。Telegram 文档里这两个码都用来表示满。
func full(err error) bool {
	return tgerr.Is(err, "STICKERS_TOO_MUCH") || tgerr.Is(err, "STICKERPACK_STICKERS_TOO_MUCH")
}

// exists 查一个贴纸包在不在。包满没满不在这里查：上限以 Telegram 为准，
// 加贴纸时它会回满了的错误，见 full。
func exists(ctx context.Context, api *tg.Client, name string) (bool, error) {
	_, err := api.MessagesGetStickerSet(ctx, &tg.MessagesGetStickerSetRequest{Stickerset: &tg.InputStickerSetShortName{ShortName: name}})
	if err == nil {
		return true, nil
	}
	if tgerr.Is(err, "STICKERSET_INVALID") {
		return false, nil
	}
	return false, err
}

// AddToPack 把 item 加进名为 name 的贴纸包，包不存在就用 title 新建。返回是否新建了。
// 错误原样返回，调用方要靠它判断包满没满（见 full）；给用户看之前用 Explain 翻一下。
func AddToPack(ctx context.Context, api *tg.Client, name, title string, item tg.InputStickerSetItem) (bool, error) {
	present, err := exists(ctx, api, name)
	if err != nil {
		return false, err
	}
	if present {
		_, err := api.StickersAddStickerToSet(ctx, &tg.StickersAddStickerToSetRequest{
			Stickerset: &tg.InputStickerSetShortName{ShortName: name}, Sticker: item})
		return false, err
	}
	_, err = api.StickersCreateStickerSet(ctx, &tg.StickersCreateStickerSetRequest{
		UserID: &tg.InputUserSelf{}, Title: title, ShortName: name, Stickers: []tg.InputStickerSetItem{item}})
	return true, err
}

// save 存贴纸：指定了包就存进那个包，Telegram 的错误原样返回；否则按 用户名_格式_序号
// 依次找一个没满的包，都满了或者不存在就新建下一个。返回实际存进的包和是否新建了。
func save(ctx context.Context, client *bot.Client, prefix string, target Pack, sticker *found) (Pack, bool, error) {
	api := client.API()
	item := tg.InputStickerSetItem{Document: sticker.document, Emoji: sticker.emoji}
	username := ownUsername(client.Self())
	title := "@" + username + " 的收藏（" + sticker.kind.label + "）"
	if target.Name != "" {
		// 旧设置只有链接名：新建时照原来的样子起标题；包已经在的话不知道它的标题，提示里显示链接名。
		creation := target.Title
		if creation == "" {
			creation = title
			if username == "" {
				creation = target.Name
			}
		}
		created, err := AddToPack(ctx, api, target.Name, creation, item)
		if created {
			target.Title = creation
		}
		return target, created, err
	}
	if username == "" {
		return Pack{}, false, kit.Fail("账号没有用户名，没法自动给贴纸包起名。先用 " + prefix + "sticker 标题 设一个默认包")
	}
	for index := 1; index <= autoPacks; index++ {
		pack := Pack{Name: username + sticker.kind.suffix + "_" + strconv.Itoa(index), Title: title}
		created, err := AddToPack(ctx, api, pack.Name, pack.Title, item)
		if full(err) {
			continue
		}
		return pack, created, Explain(err)
	}
	return Pack{}, false, kit.Failf("自动命名的 %d 个贴纸包都满了，用 %ssticker to 标题 存到别的包", autoPacks, prefix)
}

// saveTitled 存进标题是 title 的包：自己已有就用它，没有就新建，链接随机起。
func saveTitled(ctx context.Context, client *bot.Client, prefix, title string, sticker *found) (Pack, bool, error) {
	target, err := FindOrPlan(ctx, client.API(), title)
	if err != nil {
		return Pack{}, false, kit.FailWith("查不了贴纸包", Explain(err))
	}
	pack, created, err := save(ctx, client, prefix, target, sticker)
	return pack, created, Explain(err)
}

// saveDefault 存进默认包（没设就是自动命名的包）。旧设置把用户写的名字直接当了链接名，
// Telegram 不收的话（比如 man），改成拿它当标题、随机起链接名，存回设置再试一次。
func saveDefault(ctx context.Context, client *bot.Client, prefix string, saved *store.Store[settings], current settings, sticker *found) (Pack, bool, error) {
	target := Pack{Name: current.DefaultPack, Title: current.DefaultTitle}
	pack, created, err := save(ctx, client, prefix, target, sticker)
	if current.DefaultPack == "" || current.DefaultTitle != "" || !tgerr.Is(err, "PACK_SHORT_NAME_INVALID") {
		return pack, created, Explain(err)
	}
	migrated, err := FindOrPlan(ctx, client.API(), current.DefaultPack)
	if err != nil {
		return Pack{}, false, Explain(err)
	}
	// 等 Telegram 的时候别人可能改过默认包（.sticker 能借给名单里的人），改过就不覆盖。
	changed := false
	if err := saved.Update(func(value *settings) error {
		if value.DefaultPack != current.DefaultPack || value.DefaultTitle != "" {
			changed = true
			return nil
		}
		value.DefaultPack, value.DefaultTitle = migrated.Name, migrated.Title
		return nil
	}); err != nil {
		return Pack{}, false, err
	}
	if changed {
		return Pack{}, false, kit.Fail("默认贴纸包刚被改过，再发一次")
	}
	pack, created, err = save(ctx, client, prefix, migrated, sticker)
	return pack, created, Explain(err)
}

func help(prefix string) string {
	p := command.Escape(prefix)
	return "⭐ <b>收藏贴纸</b>\n\n把别人的贴纸存进你自己的贴纸包，静态、动态、视频贴纸都行。\n\n" +
		"• 回复一个贴纸发 <code>" + p + "sticker</code> 存到默认包；没设默认包就存到自动命名的 " +
		"<code>用户名_static_1</code> 这类包里，满了自动换下一个\n" +
		"• 回复贴纸发 <code>" + p + "sticker to 标题</code> 这一次存到这个标题的包\n" +
		"• <code>" + p + "sticker 标题</code> 设默认包，以后收藏都存进去\n" +
		"• <code>" + p + "sticker cancel</code> 取消默认包\n" +
		"• 不回复发 <code>" + p + "sticker</code> 看当前设置\n\n" +
		"标题是贴纸包显示出来的名字，能写中文，最长 64 个字。你已经有这个标题的包就存进那个包；没有就新建，" +
		"链接（<code>t.me/addstickers/</code> 后面那段）随机起 6 个字母。单张贴纸没有名字，只配一个 emoji，没带的随机配一个。"
}

// Register 注册 .sticker。默认贴纸包存在 data/sticker.json。
func Register(a *app.App) {
	saved := kit.NewStore(a, "sticker.json", func() settings { return settings{} })
	a.Registry.Register(&command.Command{Name: "sticker", Group: command.GroupMedia, Description: "把贴纸存进自己的贴纸包", Usage: "[to 标题|标题|cancel]", Help: help, Timeout: 2 * time.Minute,
		Handle: func(ctx context.Context, inv *command.Invocation) error {
			sub := strings.ToLower(inv.Arg(0))
			reply, err := kit.Reply(ctx, inv)
			if err != nil {
				return err
			}
			var sticker *found
			if reply != nil && reply.Raw != nil {
				sticker, _ = stickerOf(reply.Raw)
			}
			if sticker == nil {
				if reply != nil && sub == "" {
					return kit.Fail("回复的不是贴纸")
				}
				return configure(ctx, inv, saved)
			}
			current, err := saved.Read()
			if err != nil {
				return err
			}
			title := inv.Rest(1)
			if sub == "to" && !ValidTitle(title) {
				return kit.Fail(TitleRule)
			}
			if err := inv.EditText(ctx, kit.Working("正在收藏")); err != nil {
				return err
			}
			var pack Pack
			var created bool
			if sub == "to" {
				pack, created, err = saveTitled(ctx, inv.Client, inv.Prefix, title, sticker)
			} else {
				pack, created, err = saveDefault(ctx, inv.Client, inv.Prefix, saved, current, sticker)
			}
			if err != nil {
				return err
			}
			verb := "已存进"
			if created {
				verb = "新建了贴纸包并存进"
			}
			if err := inv.Edit(ctx, "✅ "+verb+" "+pack.label()); err != nil {
				return err
			}
			// 和 MiBox 一样，成功的提示 5 秒后删掉，不在对话里留痕迹。
			if kit.Sleep(ctx, 5*time.Second) == nil {
				_ = inv.Client.DeleteMessage(ctx, inv.Message)
			}
			return nil
		}})
}

// configure 处理不回复贴纸时的子命令：看设置、设默认包、取消默认包。
func configure(ctx context.Context, inv *command.Invocation, saved *store.Store[settings]) error {
	argument := inv.Rest(0)
	switch {
	case argument == "":
		current, err := saved.Read()
		if err != nil {
			return err
		}
		text := "⭐ <b>收藏贴纸</b>\n\n"
		switch username := ownUsername(inv.Client.Self()); {
		case current.DefaultPack != "":
			text += "默认贴纸包：" + Pack{Name: current.DefaultPack, Title: current.DefaultTitle}.label()
		case username != "":
			text += "没设默认包，会存进 " + command.Code(username+"_static_1") + " 这类自动命名的包"
		default:
			text += "没设默认包，账号也没有用户名，收藏前要先用 " + command.Code(inv.Prefix+"sticker 标题") + " 设一个"
		}
		return inv.Edit(ctx, text+"\n\n回复一个贴纸发 "+command.Code(inv.Prefix+"sticker")+" 收藏。")
	case strings.EqualFold(argument, "cancel"):
		if err := saved.Update(func(value *settings) error { value.DefaultPack, value.DefaultTitle = "", ""; return nil }); err != nil {
			return err
		}
		return inv.EditText(ctx, "✅ 已取消默认贴纸包")
	case strings.EqualFold(inv.Arg(0), "to"):
		return kit.Fail("要回复一个贴纸再用 to")
	case !ValidTitle(argument):
		return kit.Fail(TitleRule)
	}
	pack, err := FindOrPlan(ctx, inv.Client.API(), argument)
	if err != nil {
		return kit.FailWith("查不了贴纸包", Explain(err))
	}
	if err := saved.Update(func(value *settings) error {
		value.DefaultPack, value.DefaultTitle = pack.Name, pack.Title
		return nil
	}); err != nil {
		return err
	}
	if pack.Exists {
		return inv.Edit(ctx, "✅ 默认贴纸包已设为你已有的 "+pack.label()+"，以后收藏的贴纸都存进这个包")
	}
	return inv.Edit(ctx, "✅ 默认贴纸包已设为 "+pack.label()+"，链接随机起为 "+command.Code(pack.Name)+
		"，第一次收藏时新建，以后收藏的贴纸都存进这个包")
}
