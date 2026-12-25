// Package autoextend 实现 .autoextend：盯着某个机器人的到期通知，关机前自动点「延长」按钮。
//
// 照 TeleBox 的 autoextend 插件。适用的服务是这样的：实例快到期时，机器人发一条带「延长」
// 按钮的通知，点一次延长固定时长（比如 72 小时），可以一直续下去；按钮只在通知上出现，
// 点完就没了。做法：
//   - 每 10 分钟读一遍和机器人的对话，从带关键词的消息里认出关机时间和延长按钮；
//     原插件还另外监听新消息，通知总是提前很久就来，10 分钟扫一次足够。
//   - 到了关机前 lead 分钟去点按钮，点完等机器人回「已延长」，按它说的新关机时间排下一次；
//     没回的话按点一次延长多少小时推算。
//   - 成功和失败都发到收藏夹。关机 3 天后还没点上就不再试，只每天提醒一次。
//
// 认关机时间、认成功都靠机器人回复里的「YYYY-MM-DD HH:MM」（北京时间）和「已延长」，
// 和原插件一样，是照着它对接的那个机器人写的。
package autoextend

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tgerr"

	"github.com/MiCat-S/mibot-lite/internal/app"
	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
	"github.com/MiCat-S/mibot-lite/internal/store"
)

const (
	tickEvery     = 30 * time.Second
	scanEvery     = 10 * time.Minute
	retryEvery    = time.Minute
	giveUpAfter   = 3 * 24 * time.Hour
	failureNotice = 6 * time.Hour
	giveUpNotice  = 24 * time.Hour
	// reclickAfter 是点过按钮却没等到确认、按钮还在时，隔多久再点一次同一个按钮。
	reclickAfter = 10 * time.Minute
	historySize  = 30
	// extendedWord 是机器人确认延长成功时说的话。
	extendedWord = "已延长"

	defaultButton = "延长"
	defaultHours  = 72
	defaultLead   = 45
)

// 测试里改小。
var (
	confirmWait  = 20 * time.Second
	confirmEvery = 2 * time.Second
)

// target 是一个要自动延长的实例。
type target struct {
	ID string `json:"id"`
	// Bot 是添加时写的 @用户名 或 ID；ChatID 是解析出来的带标记 ID，之后都用它。
	Bot    string `json:"bot"`
	ChatID string `json:"chatId,omitempty"`
	// Keyword 是到期通知里一定有的词，比如实例名；同一个机器人管着几个实例时靠它区分。
	Keyword string `json:"keyword"`
	// ButtonText 是按钮文字里要有的词。
	ButtonText  string `json:"buttonText"`
	ExtendHours int    `json:"extendHours"`
	LeadMinutes int    `json:"leadMinutes"`
	Enabled     bool   `json:"enabled"`
	State       state  `json:"state"`
}

// state 是运行中记下的东西，时间都是 Unix 毫秒。只由扫描和点击改，存的时候整块替换，
// 不会盖掉同时改的设置。
type state struct {
	ShutdownAt  int64  `json:"shutdownAt,omitempty"`
	NextClickAt int64  `json:"nextClickAt,omitempty"`
	LastScanAt  int64  `json:"lastScanAt,omitempty"`
	ScanResult  string `json:"scanResult,omitempty"`
	// LastAttemptAt 在每次尝试点击前先落盘，重启后不会马上又点一次。
	LastAttemptAt int64 `json:"lastAttemptAt,omitempty"`
	// ClickedKey 是最近点过的按钮所在消息（消息 ID:编辑时间），ClickedAt 是点的时间。
	ClickedKey string `json:"clickedKey,omitempty"`
	ClickedAt  int64  `json:"clickedAt,omitempty"`
	Result     string `json:"result,omitempty"`
	// NoticeAt 是最近一次发失败提醒的时间，免得每分钟提醒一次。
	NoticeAt int64 `json:"noticeAt,omitempty"`
}

type document struct {
	Targets []target `json:"targets"`
}

func defaults() document { return document{Targets: []target{}} }

func (d *document) find(id string) (int, bool) {
	for index, item := range d.Targets {
		if item.ID == id {
			return index, true
		}
	}
	return -1, false
}

var shanghai = mustLocation("Asia/Shanghai")

func mustLocation(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return location
}

var (
	dateTime  = regexp.MustCompile(`(\d{4})-(\d{1,2})-(\d{1,2})[ T](\d{1,2}):(\d{2})(?::(\d{2}))?`)
	timeWords = regexp.MustCompile(`到期|关机`)
)

// parseTime 找出文字里第一个「YYYY-MM-DD HH:MM[:SS]」（北京时间），返回 Unix 毫秒。
func parseTime(text string) int64 {
	match := dateTime.FindStringSubmatch(text)
	if match == nil {
		return 0
	}
	number := func(index int) int {
		value, _ := strconv.Atoi(match[index])
		return value
	}
	return time.Date(number(1), time.Month(number(2)), number(3), number(4), number(5), number(6), 0, shanghai).UnixMilli()
}

// parseShutdown 认关机时间。「已延长」的消息里同时有原到期时间和新关机时间，取它后面那个。
func parseShutdown(text string) int64 {
	if index := strings.LastIndex(text, extendedWord); index >= 0 {
		return parseTime(text[index:])
	}
	return parseTime(text)
}

func formatTime(milli int64) string {
	if milli == 0 {
		return "未知"
	}
	return time.UnixMilli(milli).In(shanghai).Format("2006-01-02 15:04")
}

type service struct {
	a     *app.App
	store *store.Store[document]
	// busy 是一把锁：后台的扫描、点击和改设置的命令一次只做一件，点击时读到的设置就不会过期，
	// 存运行状态也不会盖掉刚改的设置。用通道是为了命令等锁时能随超时放弃。
	busy chan struct{}
}

func newService(a *app.App, saved *store.Store[document]) *service {
	return &service{a: a, store: saved, busy: make(chan struct{}, 1)}
}

// lock 等到锁空出来；命令超时就放弃。
func (s *service) lock(ctx context.Context) error {
	select {
	case s.busy <- struct{}{}:
		return nil
	case <-ctx.Done():
		return kit.Fail("正在扫描或点击，稍后再试")
	}
}

func (s *service) tryLock() bool {
	select {
	case s.busy <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *service) unlock() { <-s.busy }

// Register 注册 .autoextend 和每 30 秒看一次的后台任务。数据存在 data/autoextend.json。
func Register(a *app.App) {
	s := newService(a, kit.NewStore(a, "autoextend.json", defaults))
	a.Registry.Register(&command.Command{Name: "autoextend", Group: command.GroupAccount, Description: "自动点机器人的延长按钮",
		Usage: "[add|del|toggle|scan|clicknow|set]", Help: help, Timeout: 2 * time.Minute, Handle: s.handle})
	a.Registry.AddJob(s.schedule)
}

func help(prefix string) string {
	p := command.Escape(prefix)
	c := func(text string) string { return "<code>" + p + "autoextend" + text + "</code>" }
	return "🔋 <b>自动延长</b>\n\n盯着机器人发来的到期通知，关机前自动点通知上的「延长」按钮，按机器人回复的新关机时间排下一次；" +
		"成功和失败都发到收藏夹。适用于到期前发通知、点一次延长固定时长的服务。\n\n" +
		"• " + c("") + " 看全部目标的状态\n" +
		"• " + c(" add ID @机器人 关键词 [按钮词] [小时]") + " 添加。关键词是通知里一定有的词（比如实例名），按钮词默认「延长」，" +
		"小时是点一次延长多久，默认 72\n" +
		"• " + c(" del ID") + " 删除\n" +
		"• " + c(" toggle ID") + " 开启或关闭\n" +
		"• " + c(" scan [ID]") + " 立即读一遍对话，只看不点\n" +
		"• " + c(" clicknow ID") + " 立即点一次\n" +
		"• " + c(" set ID lead 分钟") + " 关机前多少分钟点，默认 45\n" +
		"• " + c(" set ID hours 小时") + " 点一次延长多少小时\n\n" +
		"只有一个目标时，toggle、scan、clicknow 可以不写 ID。关机时间按通知里 <code>2026-12-28 10:00</code> 这样的时间（北京时间）认；" +
		"机器人回了带「已延长」的消息，或者点按钮时弹出「成功」，才算延长成功。"
}

func (s *service) handle(ctx context.Context, inv *command.Invocation) error {
	sub := strings.ToLower(inv.Arg(0))
	switch sub {
	case "", "list", "ls", "status":
		return s.status(ctx, inv)
	case "add", "del", "delete", "rm", "toggle", "scan", "clicknow", "set":
		if err := s.lock(ctx); err != nil {
			return err
		}
		defer s.unlock()
	}
	switch sub {
	case "add":
		return s.add(ctx, inv)
	case "del", "delete", "rm":
		return s.remove(ctx, inv)
	case "toggle":
		return s.toggle(ctx, inv)
	case "scan":
		return s.scanCommand(ctx, inv)
	case "clicknow":
		return s.clickCommand(ctx, inv)
	case "set":
		return s.set(ctx, inv)
	}
	return kit.Failf("没有这个子命令：%s，%shelp autoextend 看用法", inv.Arg(0), inv.Prefix)
}

func describe(item target) string {
	mark := "🔴"
	if item.Enabled {
		mark = "🟢"
	}
	lines := []string{
		fmt.Sprintf("%s %s · %s · 关键词 %s · 按钮「%s」", mark, command.Code(item.ID), command.Escape(item.Bot),
			command.Code(item.Keyword), command.Escape(item.ButtonText)),
		fmt.Sprintf("　每次延长 %d 小时，关机前 %d 分钟点", item.ExtendHours, item.LeadMinutes),
		"　关机：" + formatTime(item.State.ShutdownAt) + "；下次点：" + formatTime(item.State.NextClickAt),
	}
	if item.State.LastScanAt != 0 {
		lines = append(lines, "　最近扫描："+formatTime(item.State.LastScanAt)+" "+command.Escape(item.State.ScanResult))
	}
	if item.State.Result != "" {
		lines = append(lines, "　最近结果："+command.Escape(item.State.Result))
	}
	return strings.Join(lines, "\n")
}

func (s *service) status(ctx context.Context, inv *command.Invocation) error {
	doc, err := s.store.Read()
	if err != nil {
		return err
	}
	if len(doc.Targets) == 0 {
		return inv.Edit(ctx, help(inv.Prefix))
	}
	parts := []string{"🔋 <b>自动延长</b>"}
	for _, item := range doc.Targets {
		parts = append(parts, describe(item))
	}
	return inv.Edit(ctx, strings.Join(parts, "\n\n"))
}

// pick 找命令里写的目标；没写而且只有一个目标时就是它。
func pick(doc document, id, prefix string) (target, error) {
	if id == "" {
		if len(doc.Targets) == 1 {
			return doc.Targets[0], nil
		}
		return target{}, kit.Failf("有 %d 个目标，要写 ID，%sautoextend 看全部", len(doc.Targets), prefix)
	}
	index, ok := doc.find(id)
	if !ok {
		return target{}, kit.Failf("没有叫 %s 的目标，%sautoextend 看全部", id, prefix)
	}
	return doc.Targets[index], nil
}

func (s *service) add(ctx context.Context, inv *command.Invocation) error {
	usage := "autoextend add ID @机器人 关键词 [按钮词] [小时]"
	id, botName, keyword := inv.Arg(1), inv.Arg(2), inv.Arg(3)
	if id == "" || botName == "" || keyword == "" {
		return kit.Usage(inv.Prefix, usage)
	}
	item := target{ID: id, Bot: botName, Keyword: keyword, ButtonText: kit.OrDefault(inv.Arg(4), defaultButton),
		ExtendHours: defaultHours, LeadMinutes: defaultLead, Enabled: true}
	if raw := inv.Arg(5); raw != "" {
		hours, err := strconv.Atoi(raw)
		if err != nil || hours < 1 {
			return kit.Fail("小时要写正整数")
		}
		item.ExtendHours = hours
	}
	if err := item.validTiming(); err != nil {
		return err
	}
	peer, err := inv.Client.ResolveTarget(ctx, botName)
	if err != nil {
		return kit.FailWith("找不到这个机器人", err)
	}
	item.ChatID = bot.InputPeerID(peer)
	err = s.store.Update(func(doc *document) error {
		if _, exists := doc.find(id); exists {
			return kit.Failf("已经有叫 %s 的目标了，换个 ID 或先删掉", id)
		}
		doc.Targets = append(doc.Targets, item)
		return nil
	})
	if err != nil {
		return err
	}
	// 加完马上扫一遍，用户能立刻看到认没认出通知。
	s.scan(ctx, inv.Client, item, "添加后扫描", time.Now())
	doc, err := s.store.Read()
	if err != nil {
		return err
	}
	if index, ok := doc.find(id); ok {
		item = doc.Targets[index]
	}
	return inv.Edit(ctx, "✅ 已添加\n\n"+describe(item))
}

// validTiming 检查提前量：要比一次延长的时长短，不然刚点完就又到点了。
func (t target) validTiming() error {
	if t.LeadMinutes < 1 || t.LeadMinutes >= t.ExtendHours*60 {
		return kit.Failf("关机前点的分钟数要大于 0、小于一次延长的时长（%d 小时）", t.ExtendHours)
	}
	return nil
}

func (s *service) remove(ctx context.Context, inv *command.Invocation) error {
	id := inv.Arg(1)
	if id == "" {
		return kit.Usage(inv.Prefix, "autoextend del ID")
	}
	err := s.store.Update(func(doc *document) error {
		index, ok := doc.find(id)
		if !ok {
			return kit.Failf("没有叫 %s 的目标，%sautoextend 看全部", id, inv.Prefix)
		}
		doc.Targets = slices.Delete(doc.Targets, index, index+1)
		return nil
	})
	if err != nil {
		return err
	}
	return inv.EditText(ctx, "✅ 已删除 "+id)
}

func (s *service) toggle(ctx context.Context, inv *command.Invocation) error {
	var enabled bool
	var id string
	err := s.store.Update(func(doc *document) error {
		item, err := pick(*doc, inv.Arg(1), inv.Prefix)
		if err != nil {
			return err
		}
		index, _ := doc.find(item.ID)
		doc.Targets[index].Enabled = !item.Enabled
		enabled, id = !item.Enabled, item.ID
		return nil
	})
	if err != nil {
		return err
	}
	return inv.EditText(ctx, "✅ "+id+" 已"+map[bool]string{true: "开启", false: "关闭"}[enabled])
}

func (s *service) set(ctx context.Context, inv *command.Invocation) error {
	usage := "autoextend set ID lead|hours 数字"
	id, field, raw := inv.Arg(1), strings.ToLower(inv.Arg(2)), inv.Arg(3)
	value, err := strconv.Atoi(raw)
	if id == "" || (field != "lead" && field != "hours") || err != nil || value < 1 {
		return kit.Usage(inv.Prefix, usage)
	}
	var updated target
	err = s.store.Update(func(doc *document) error {
		index, ok := doc.find(id)
		if !ok {
			return kit.Failf("没有叫 %s 的目标，%sautoextend 看全部", id, inv.Prefix)
		}
		item := doc.Targets[index]
		if field == "lead" {
			item.LeadMinutes = value
		} else {
			item.ExtendHours = value
		}
		if err := item.validTiming(); err != nil {
			return err
		}
		// 提前量变了，按已知的关机时间重排下一次点击。
		if item.State.ShutdownAt != 0 {
			item.State.NextClickAt = clickAt(item.State.ShutdownAt, time.Now().UnixMilli(), item.LeadMinutes)
		}
		doc.Targets[index] = item
		updated = item
		return nil
	})
	if err != nil {
		return err
	}
	return inv.Edit(ctx, "✅ 已修改\n\n"+describe(updated))
}

func (s *service) scanCommand(ctx context.Context, inv *command.Invocation) error {
	doc, err := s.store.Read()
	if err != nil {
		return err
	}
	targets := doc.Targets
	if inv.Arg(1) != "" || len(targets) == 0 {
		item, err := pick(doc, inv.Arg(1), inv.Prefix)
		if err != nil {
			return err
		}
		targets = []target{item}
	}
	for _, item := range targets {
		s.scan(ctx, inv.Client, item, "手动扫描", time.Now())
	}
	return s.status(ctx, inv)
}

func (s *service) clickCommand(ctx context.Context, inv *command.Invocation) error {
	doc, err := s.store.Read()
	if err != nil {
		return err
	}
	item, err := pick(doc, inv.Arg(1), inv.Prefix)
	if err != nil {
		return err
	}
	if err := inv.EditText(ctx, kit.Working("正在点 "+item.ID+" 的延长按钮")); err != nil {
		return err
	}
	ok, message := s.attempt(ctx, inv.Client, item, "手动", true, time.Now())
	if !ok {
		return kit.Fail(message)
	}
	return inv.EditText(ctx, "✅ "+message)
}

// isTimeout 判断点按钮时是不是机器人没在时限里答复：按钮可能已经生效，要看后面的回复。
func isTimeout(err error) bool { return tgerr.Is(err, "BOT_RESPONSE_TIMEOUT") }
