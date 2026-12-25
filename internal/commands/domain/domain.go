// Package domain 实现 .domain：记下要手动续期的域名，到了可续期的时候每天提醒一次。
//
// 照 TeleBox 的 domain 插件：pp.ua、dpdns.org 这类免费域名每年要去官网手动续，
// 到期前若干天（默认 120 天）才开放续期。记下到期日后，每天北京时间 12:30 看一遍，
// 到了可续期的发一条提醒，已经过期的只提醒一次。和原插件不同的地方：
//   - 编号固定不变，删了也不补位；不用原插件按官网和账号算出来的字母编号。
//   - 提醒默认发到收藏夹；原插件不设接收人就不发，记了也白记。
//   - 12:30 服务没在跑的话，当天回来后补发。
package domain

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MiCat-S/mibot-lite/internal/app"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
	"github.com/MiCat-S/mibot-lite/internal/store"
)

const (
	// defaultEarly 是到期前多少天开放续期，原插件的默认值。
	defaultEarly = 120
	maxEarly     = 365
	// validityDays 是续一次管多少天，原插件固定一年。
	validityDays = 365
	// checkMinute 是每天检查的时刻（北京时间 12:30），从零点算起的分钟数。
	checkMinute = 12*60 + 30
	// retryAfter 是提醒没发出去时，隔多久再试。
	retryAfter = 30 * time.Minute
	pageSize   = 10
	isoDate    = "2006-01-02"
)

// record 是一个要续期的域名。字段名和原插件一样。
type record struct {
	// ID 是编号，加的时候取最大的加一，删了别的也不变。
	ID       int    `json:"id"`
	Domain   string `json:"domain"`
	Official string `json:"official"`
	Account  string `json:"account,omitempty"`
	// Expiry 是到期日，2006-01-02。
	Expiry string `json:"expiry"`
	// Early 是到期前多少天可以续。
	Early int `json:"early"`
	// ExpiredNotice 是已经发过「已过期」提醒的那个到期日。到期日一改（续期、编辑），
	// 它就对不上了，新的到期日过期时会再提醒一次。注册日不单独存，按到期日往前推一年算，和原插件一样。
	ExpiredNotice string `json:"expiredNotice,omitempty"`
}

// document 是 data/domain.json。
type document struct {
	// ReceiptTo 是提醒发往的对话：空着发到收藏夹，off 不发。
	ReceiptTo string `json:"receiptTo,omitempty"`
	// OfficialMap 是用户加的「后缀 → 官网」，后缀统一写成 .xxx.com。
	OfficialMap map[string]string `json:"officialMap,omitempty"`
	// LastCheckDate 是最近一次检查完的日期，同一天不再检查。
	LastCheckDate string   `json:"lastCheckDate,omitempty"`
	Domains       []record `json:"domains"`
}

func defaults() document { return document{Domains: []record{}} }

var shanghai = mustLocation("Asia/Shanghai")

func mustLocation(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return location
}

// today 是 now 在北京时间的日期。
func today(now time.Time) string { return now.In(shanghai).Format(isoDate) }

var (
	yearFirst = regexp.MustCompile(`^(\d{4})[-/.](\d{1,2})[-/.](\d{1,2})$`)
	dayFirst  = regexp.MustCompile(`^(\d{1,2})[-/.](\d{1,2})[-/.](\d{4})$`)
	// dateInLine 和 daysLeftInLine 从批量导入的一行里找日期和「剩 N 天」。
	dateInLine     = regexp.MustCompile(`\d{4}[-/.]\d{1,2}[-/.]\d{1,2}|\d{1,2}[-/.]\d{1,2}[-/.]\d{4}`)
	daysLeftInLine = regexp.MustCompile(`剩\s*(\d+)\s*天`)
	domainInLine   = regexp.MustCompile(`(?i)[a-z0-9-]+(?:\.[a-z0-9-]+)+`)
	urlInLine      = regexp.MustCompile(`(?i)https?://\S+`)
	emailInLine    = regexp.MustCompile(`\S+@\S+`)
)

// dateFormats 是给用户看的日期写法。
const dateFormats = "2027-09-30、2027/9/30、2027.9.30 或 30/9/2027"

// parseDate 认年在前（2027-09-30、2027/9/30、2027.9.30）和日在前（30/9/2027）两种写法，
// 返回 2006-01-02；不是合法日期返回 false。
func parseDate(text string) (string, bool) {
	text = strings.TrimSpace(text)
	var year, month, day string
	if match := yearFirst.FindStringSubmatch(text); match != nil {
		year, month, day = match[1], match[2], match[3]
	} else if match := dayFirst.FindStringSubmatch(text); match != nil {
		day, month, year = match[1], match[2], match[3]
	} else {
		return "", false
	}
	y, _ := strconv.Atoi(year)
	m, _ := strconv.Atoi(month)
	d, _ := strconv.Atoi(day)
	date := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if date.Year() != y || int(date.Month()) != m || date.Day() != d {
		return "", false
	}
	return date.Format(isoDate), true
}

func mustDate(date string) time.Time {
	parsed, _ := time.Parse(isoDate, date)
	return parsed
}

// daysBetween 是 from 到 to 相差的天数，to 在后为正。
func daysBetween(from, to string) int {
	return int(mustDate(to).Sub(mustDate(from)).Hours() / 24)
}

func addDays(date string, days int) string { return mustDate(date).AddDate(0, 0, days).Format(isoDate) }

// addYear 往后延一年。2 月 29 日延到平年落在 2 月 28 日，不跑到 3 月 1 日。
func addYear(date string) string {
	start := mustDate(date)
	next := start.AddDate(1, 0, 0)
	if next.Month() != start.Month() {
		next = next.AddDate(0, 0, -next.Day())
	}
	return next.Format(isoDate)
}

// cleanDomain 把 https://xxx.pp.ua/ 这类写法收成 xxx.pp.ua；不像域名返回 false。
func cleanDomain(text string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(text))
	value = strings.TrimPrefix(strings.TrimPrefix(value, "https://"), "http://")
	value, _, _ = strings.Cut(value, "/")
	value, _, _ = strings.Cut(value, "?")
	value, _, _ = strings.Cut(value, "#")
	value = strings.Trim(value, ".")
	if value == "" || !strings.Contains(value, ".") || strings.Contains(value, "..") {
		return "", false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return "", false
		}
	}
	return value, true
}

// isURL 判断是不是 http(s) 开头的官网地址。
func isURL(text string) bool {
	lower := strings.ToLower(text)
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

// cleanOfficial 去掉官网末尾的 /：https://nic.pp.ua/ 和 https://nic.pp.ua 是同一个，列表里只分一组。
func cleanOfficial(url string) string { return strings.TrimRight(strings.TrimSpace(url), "/") }

// cleanSuffix 把 indevs.in、.indevs.in、*.indevs.in 统一成 .indevs.in；不对的返回 false。
func cleanSuffix(text string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(text))
	value = strings.TrimLeft(strings.TrimPrefix(value, "*"), ".")
	if _, ok := cleanDomain("x." + value); !ok || value == "" || strings.HasSuffix(value, ".") {
		return "", false
	}
	return "." + value, true
}

// builtinOfficial 是原插件内置的后缀和官网。
var builtinOfficial = []struct {
	suffixes []string
	official string
}{
	{[]string{".dpdns.org", ".qzz.io", ".qd.je", ".us.kg", ".xx.kg"}, "https://dashboard.digitalplat.org"},
	{[]string{".pp.ua"}, "https://nic.pp.ua"},
	{[]string{".eu.cc"}, "https://www.gname.vip/tld-eu-cc.html#registered"},
	{[]string{".indevs.in", ".ryzedns.org", ".sryze.cc", ".nx.kg"}, "https://domain.stackryze.com"},
}

// inferOfficial 按后缀猜官网：先看用户加的，后缀越长越优先；再看内置的；都没有返回空。
func inferOfficial(domain string, custom map[string]string) string {
	best, url := "", ""
	for suffix, official := range custom {
		if strings.HasSuffix(domain, suffix) && len(suffix) > len(best) {
			best, url = suffix, official
		}
	}
	if best != "" {
		return url
	}
	for _, entry := range builtinOfficial {
		for _, suffix := range entry.suffixes {
			if strings.HasSuffix(domain, suffix) {
				return entry.official
			}
		}
	}
	return ""
}

// originOf 是官网地址的协议加主机部分，列表里显示用；链接点开仍是完整地址。
func originOf(url string) string {
	scheme, rest, ok := strings.Cut(url, "://")
	if !ok {
		return url
	}
	host, _, _ := strings.Cut(rest, "/")
	host, _, _ = strings.Cut(host, "#")
	host, _, _ = strings.Cut(host, "?")
	return scheme + "://" + host
}

func (d *document) nextID() int {
	next := 1
	for _, item := range d.Domains {
		next = max(next, item.ID+1)
	}
	return next
}

// find 按编号或域名找记录。
func (d *document) find(target string) (int, bool) {
	if kit.IsDigits(target) {
		id, _ := strconv.Atoi(target)
		for index, item := range d.Domains {
			if item.ID == id {
				return index, true
			}
		}
		return -1, false
	}
	domain, ok := cleanDomain(target)
	if !ok {
		return -1, false
	}
	for index, item := range d.Domains {
		if item.Domain == domain {
			return index, true
		}
	}
	return -1, false
}

// upsert 加一条记录；域名已经有了就更新到期日，没写的字段沿用旧的，编号不变。返回是不是新加的。
func (d *document) upsert(item record, officialGiven, accountGiven, earlyGiven bool) (record, bool) {
	for index, old := range d.Domains {
		if old.Domain != item.Domain {
			continue
		}
		item.ID = old.ID
		// 到期日没变（比如重复导入同一份列表）就还算提醒过，不再发一次「已过期」。
		if item.Expiry == old.Expiry {
			item.ExpiredNotice = old.ExpiredNotice
		}
		if !officialGiven {
			item.Official = old.Official
		}
		if !accountGiven {
			item.Account = old.Account
		}
		if !earlyGiven {
			item.Early = old.Early
		}
		d.Domains[index] = item
		return item, false
	}
	item.ID = d.nextID()
	if !officialGiven {
		item.Official = inferOfficial(item.Domain, d.OfficialMap)
	}
	d.Domains = append(d.Domains, item)
	return item, true
}

// daysLeft 是到 today 为止还剩几天，过期为负。
func (r record) daysLeft(day string) int { return daysBetween(day, r.Expiry) }

// registered 是注册日：原插件按每次续一年算，到期日往前推 365 天。
func (r record) registered() string { return addDays(r.Expiry, -validityDays) }

// renewFrom 是可以开始续期的日期。
func (r record) renewFrom() string { return addDays(r.Expiry, -r.early()) }

func (r record) early() int {
	if r.Early <= 0 {
		return defaultEarly
	}
	return r.Early
}

// due 判断今天要不要提醒：到了可续期的时候每天都提醒；过期了只提醒一次。
func (r record) due(day string) bool {
	left := r.daysLeft(day)
	if left < 0 {
		return r.ExpiredNotice != r.Expiry
	}
	return left <= r.early()
}

// line 是一条记录在列表和提醒里的样子。
func (r record) line(day string) string {
	left := r.daysLeft(day)
	var status string
	switch {
	case left < 0:
		status = fmt.Sprintf("🔴 已过期 %d 天", -left)
	case left == 0:
		status = "🔴 今天到期"
	case left <= r.early():
		status = fmt.Sprintf("🟡 剩 %d 天，可以续了", left)
	default:
		status = fmt.Sprintf("🟢 剩 %d 天", left)
	}
	text := command.Code(strconv.Itoa(r.ID)) + " " + command.Code(r.Domain) + " " + status +
		"\n　注册 " + r.registered() + " · 到期 " + r.Expiry + " · 可续日 " + r.renewFrom()
	if r.Account != "" {
		text += " · 👤 " + command.Code(r.Account)
	}
	return text
}

// sortForDisplay 按官网分组排好：组的先后按 all 里各官网第一次出现的顺序（编号小的在前），
// 没填官网的放最后；组内按编号排。
func sortForDisplay(items, all []record) []record {
	order := map[string]int{}
	byID := slices.Clone(all)
	sort.Slice(byID, func(i, j int) bool { return byID[i].ID < byID[j].ID })
	for _, item := range byID {
		if _, seen := order[item.Official]; !seen && item.Official != "" {
			order[item.Official] = len(order)
		}
	}
	rank := func(item record) int {
		if position, ok := order[item.Official]; ok {
			return position
		}
		return len(order)
	}
	items = slices.Clone(items)
	sort.SliceStable(items, func(i, j int) bool {
		if rank(items[i]) != rank(items[j]) {
			return rank(items[i]) < rank(items[j])
		}
		return items[i].ID < items[j].ID
	})
	return items
}

// render 列出排好的 items，官网变了就起一个组头。
func render(items []record, day string) string {
	var lines []string
	for index, item := range items {
		if index == 0 || items[index-1].Official != item.Official {
			if index > 0 {
				lines = append(lines, "")
			}
			lines = append(lines, groupHeader(item.Official))
		}
		lines = append(lines, item.line(day))
	}
	return strings.Join(lines, "\n")
}

func groupHeader(official string) string {
	if official == "" {
		return "<b>未填官网</b>"
	}
	return `<b><a href="` + command.Escape(official) + `">` + command.Escape(originOf(official)) + `</a></b>`
}

type service struct {
	a     *app.App
	store *store.Store[document]
	// retryAt 是提醒发送失败后，最早什么时候再试；只在内存里，重启后直接再试。
	mu      sync.Mutex
	retryAt time.Time
}

// Register 注册 .domain 和每天检查一次的后台任务。数据存在 data/domain.json。
func Register(a *app.App) {
	s := &service{a: a, store: kit.NewStore(a, "domain.json", defaults)}
	a.Registry.Register(&command.Command{Name: "domain", Group: command.GroupTools, Description: "提醒续期免费域名",
		Usage: "[ls|add|import|edit|renew|rm|map|notify]", Help: help, Handle: s.handle})
	a.Registry.AddJob(s.schedule)
}

func help(prefix string) string {
	p := command.Escape(prefix)
	c := func(text string) string { return "<code>" + p + "domain" + text + "</code>" }
	return "🔔 <b>域名续期提醒</b>\n\n记下要手动续期的免费域名（pp.ua、dpdns.org 这类），到了可以续的时候，每天北京时间 12:30 提醒一次；" +
		"已经过期的只提醒一次。\n\n" +
		"<b>加和看</b>\n" +
		"• " + c(" add 域名 [官网] 到期日 [提前天数] [账号]") + " 加一个，域名已有就更新到期日。官网不写按后缀猜，提前天数默认 120\n" +
		"• " + c(" import [官网] [提前天数] [账号]") + " 批量加：列表写在命令下面，或者回复一条列表消息。" +
		"每行 <code>域名 到期日</code> 或 <code>域名 剩 N 天</code>；单独一行邮箱表示后面几行都归这个账号\n" +
		"• " + c(" ls [账号] [页码]") + " 按官网分组列出，一页 10 个；只发 " + c("") + " 也是列出\n\n" +
		"<b>改和删</b>\n" +
		"• " + c(" renew 编号|域名… [新到期日]") + " 续完了发这个，不写日期就在原到期日上延一年\n" +
		"• " + c(" edit 编号|域名… expiry|date|early|official|account 新值") + " 改到期日、注册日（到期日跟着改成一年后）、" +
		"提前天数、官网、账号；官网和账号写 - 是清空\n" +
		"• " + c(" rm 编号|域名…|all") + " 删除\n\n" +
		"<b>设置</b>\n" +
		"• " + c(" map [后缀 官网]") + " 记下某个后缀的官网，以后加这个后缀的域名自动填上（已有的不动）；不带参数看全部\n" +
		"• " + c(" unmap 后缀") + " 删掉一条后缀\n" +
		"• " + c(" notify [对话|off]") + " 提醒发到哪个对话，默认收藏夹\n\n" +
		"日期可以写 " + dateFormats + "。"
}

func (s *service) handle(ctx context.Context, inv *command.Invocation) error {
	switch sub := strings.ToLower(inv.Arg(0)); sub {
	case "", "ls", "list":
		return s.list(ctx, inv, inv.Args[min(1, len(inv.Args)):])
	case "add":
		return s.add(ctx, inv)
	case "import", "batch":
		return s.importList(ctx, inv)
	case "edit":
		return s.edit(ctx, inv)
	case "renew":
		return s.renew(ctx, inv)
	case "rm", "del", "delete":
		return s.remove(ctx, inv)
	case "map":
		return s.mapSuffix(ctx, inv)
	case "unmap":
		return s.unmapSuffix(ctx, inv)
	case "notify", "setreceipt":
		return s.notify(ctx, inv)
	default:
		if kit.IsDigits(sub) {
			return s.list(ctx, inv, inv.Args)
		}
	}
	return kit.Failf("没有这个子命令：%s，%shelp domain 看用法", inv.Arg(0), inv.Prefix)
}

// list 列出域名。参数是 [账号] [页码]，都可以省略。
func (s *service) list(ctx context.Context, inv *command.Invocation, args []string) error {
	doc, err := s.store.Read()
	if err != nil {
		return err
	}
	if len(doc.Domains) == 0 {
		return inv.Edit(ctx, help(inv.Prefix))
	}
	page := 1
	if len(args) > 0 && kit.IsDigits(args[len(args)-1]) {
		page, _ = strconv.Atoi(args[len(args)-1])
		args = args[:len(args)-1]
	}
	account := strings.Join(args, " ")
	items := doc.Domains
	if account != "" {
		items = nil
		for _, item := range doc.Domains {
			if strings.EqualFold(item.Account, account) {
				items = append(items, item)
			}
		}
		if len(items) == 0 {
			return kit.Failf("没有账号是 %s 的域名", account)
		}
	}
	day := today(time.Now())
	pages := (len(items) + pageSize - 1) / pageSize
	page = kit.Clamp(page, 1, pages)
	// 先按分组排好再切页，翻页时组的顺序不会乱。
	sorted := sortForDisplay(items, doc.Domains)
	chunk := sorted[(page-1)*pageSize : min(page*pageSize, len(sorted))]
	title := "🔔 <b>域名续期提醒</b>"
	if account != "" {
		title += "（" + command.Escape(account) + "）"
	}
	text := title + "\n\n" + render(chunk, day) + fmt.Sprintf("\n\n共 %d 个", len(items))
	if pages > 1 {
		next := ""
		if page < pages {
			next = "，下一页 " + command.Code(inv.Prefix+"domain ls "+strings.TrimSpace(account+" "+strconv.Itoa(page+1)))
		}
		text += fmt.Sprintf("，第 %d/%d 页%s", page, pages, next)
	}
	return inv.Edit(ctx, text)
}
