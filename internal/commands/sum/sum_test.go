package sum

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/robfig/cron/v3"

	"github.com/MiCat-S/mibot-lite/internal/app"
	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/ai"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
	"github.com/MiCat-S/mibot-lite/internal/store"
)

// TestSumCronParsing 检查五字段和六字段（带秒）的 Cron 都能解析，时间点正确。
func TestSumCronParsing(t *testing.T) {
	base := time.Date(2026, 9, 24, 10, 7, 30, 0, time.Local)
	cases := []struct {
		spec string
		want time.Time
	}{
		{"0 */2 * * *", time.Date(2026, 9, 24, 12, 0, 0, 0, time.Local)},
		{"0 0 */2 * * *", time.Date(2026, 9, 24, 12, 0, 0, 0, time.Local)},
		{"0 */30 * * * *", time.Date(2026, 9, 24, 10, 30, 0, 0, time.Local)},
		{"15 0 9,21 * * *", time.Date(2026, 9, 24, 21, 0, 15, 0, time.Local)},
		{"0 0 * * *", time.Date(2026, 9, 25, 0, 0, 0, 0, time.Local)},
		{"30 8 * * MON-FRI", time.Date(2026, 9, 25, 8, 30, 0, 0, time.Local)},
	}
	for _, test := range cases {
		next, ok := sumNextRun(test.spec, base)
		if !ok || !next.Equal(test.want) {
			t.Errorf("%q: got %v %v, want %v", test.spec, next, ok, test.want)
		}
	}
	if _, ok := sumNextRun("61 * * * *", base); ok {
		t.Error("无效的表达式应解析失败")
	}
}

// TestSumIntervalCron 检查简写间隔和原样接受的 Cron。
func TestSumIntervalCron(t *testing.T) {
	valid := map[string]string{
		"30m": "*/30 * * * *", "2h": "0 */2 * * *", "1d": "0 0 * * *",
		"0 0 */2 * * *": "0 0 */2 * * *", "30  */2 * * *": "30 */2 * * *",
	}
	for interval, want := range valid {
		if got, err := sumIntervalCron(interval); err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", interval, got, err, want)
		}
	}
	for _, interval := range []string{"7m", "5h", "2d", "abc", "0 0 99 * * *", "1 2 3"} {
		if _, err := sumIntervalCron(interval); err == nil {
			t.Errorf("%q 应报错", interval)
		}
	}
}

// TestSumAddSyntax 检查 add 的参数拆分：简写间隔、带引号的 Cron、直接写开的五/六字段 Cron。
func TestSumAddSyntax(t *testing.T) {
	cases := []struct {
		args             []string
		target, interval string
		rest             []string
	}{
		{[]string{"here", "2h", "100"}, "here", "2h", []string{"100"}},
		{[]string{"@g", "30 */2 * * *", "--spoiler"}, "@g", "30 */2 * * *", []string{"--spoiler"}},
		{[]string{"here", "0", "0", "9,21", "*", "*", "*", "200"}, "here", "0 0 9,21 * * *", []string{"200"}},
		{[]string{"here", "30", "*/2", "*", "*", "*", "100"}, "here", "30 */2 * * *", []string{"100"}},
		{[]string{"here", "0", "9", "*", "*", "MON-FRI", "--time", "12"}, "here", "0 9 * * MON-FRI", []string{"--time", "12"}},
		{[]string{"here"}, "here", "", []string{}},
	}
	for _, test := range cases {
		target, interval, rest := sumAddSyntax(test.args)
		if target != test.target || interval != test.interval || strings.Join(rest, ",") != strings.Join(test.rest, ",") {
			t.Errorf("%v: got %q %q %v", test.args, target, interval, rest)
		}
	}
	inv := &command.Invocation{Prefix: ".", Text: `.sum add here "0 0 */2 * * *" 100 '备注 一'` + "\n第二行", Args: []string{"add", "here"}}
	if got := sumAddArguments(inv); strings.Join(got, "|") != "here|0 0 */2 * * *|100|备注 一" {
		t.Errorf("引号切词不对：%q", got)
	}
}

// TestSumAddOptions 检查 --time、--provider、--spoiler/--no-spoiler、消息数和备注。
func TestSumAddOptions(t *testing.T) {
	options, err := sumParseAddOptions([]string{"200", "--time", "12", "--provider", "sum-main", "--no-spoiler", "早报", "群"})
	if err != nil || options.count != 200 || options.timeRange != 12 || options.provider != "sum-main" || options.spoiler == nil || *options.spoiler || options.remark != "早报 群" {
		t.Fatalf("got %+v %v", options, err)
	}
	for _, rest := range [][]string{{"--time"}, {"--time", "0"}, {"--time", "721"}, {"--provider"}} {
		if _, err := sumParseAddOptions(rest); err == nil {
			t.Errorf("%v 应报错", rest)
		}
	}
}

// TestSumTargetKind 检查目标的规整：数字 ID、私有群链接、公开链接、@用户名和邀请链接。
func TestSumTargetKind(t *testing.T) {
	cases := []struct {
		target, want string
		invite       bool
	}{
		{"here", "here", false},
		{"-1001234", "-1001234", false},
		{"https://t.me/c/1234/56", "-1001234", false},
		{"t.me/somegroup", "@somegroup", false},
		{"https://t.me/somegroup/12", "@somegroup", false},
		{"@somegroup", "@somegroup", false},
		{"somegroup", "@somegroup", false},
		{"https://t.me/+AbC_d-1", "AbC_d-1", true},
		{"t.me/joinchat/XyZ", "XyZ", true},
	}
	for _, test := range cases {
		got, invite := sumTargetKind(test.target)
		if got != test.want || invite != test.invite {
			t.Errorf("%q: got %q %v", test.target, got, invite)
		}
	}
}

// TestSumMessageText 检查发给 AI 的每行都带时间，附件注明文件名。
func TestSumMessageText(t *testing.T) {
	date := int(time.Date(2026, 9, 24, 9, 5, 0, 0, time.Local).Unix())
	if got := sumMessageText(date, "小明", "你好", ""); got != "[2026-09-24 09:05] 小明: 你好" {
		t.Errorf("got %q", got)
	}
	if got := sumMessageText(date, "小明", "看这个", "a.pdf"); got != "[2026-09-24 09:05] 小明: 看这个 [文件: a.pdf]" {
		t.Errorf("got %q", got)
	}
	if got := sumMessageText(date, "小明", "", "[图片]"); got != "[2026-09-24 09:05] 小明: [文件: [图片]]" {
		t.Errorf("got %q", got)
	}
}

// v2Database 是 MiBox 新版 sum 迁移后的数据：服务商挪进了 ai，任务存 ai 标签。
const v2Database = `{"seq":"3","tasks":[
 {"id":"1","cron":"0 0 */2 * * *","chatId":"-1001","interval":"2h","messageCount":100,"pushTarget":"me","aiProvider":"sum-main","useSpoiler":false,"createdAt":"2026-09-01T00:00:00.000Z","lastRunAt":"2026-09-20T01:02:03.000Z","lastError":"总结执行失败"},
 {"id":"3","cron":"0 */30 * * * *","chatId":"-1002","interval":"30m","messageCount":50,"timeRange":6,"useSpoiler":true,"createdAt":"2026-09-02T00:00:00.000Z"}],
 "aiConfig":{"providers":{},"default_prompt":"p","default_spoiler":false,"max_output_length":0,"link_preview":false,"aiMigrated":true}}`

// TestSumV2Data 检查 MiBox 新版数据：能读、写回时不丢 timeRange，服务商按 ai 标签解析。
func TestSumV2Data(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sum.json")
	if err := os.WriteFile(path, []byte(v2Database), 0o600); err != nil {
		t.Fatal(err)
	}
	service := &sumService{store: store.New(path, sumDefaults)}
	db, err := service.read()
	if err != nil {
		t.Fatal(err)
	}
	if db.Tasks[1].TimeRange != 6 || !db.AIConfig.AIMigrated || string(db.Seq) != "3" {
		t.Fatalf("读取不对：%+v", db)
	}
	if err := service.update(func(db *sumDB) error { db.Tasks[0].Remark = "x"; return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"timeRange": 6`) {
		t.Fatalf("写回时丢了 timeRange：%s", raw)
	}
	for _, task := range db.Tasks {
		if _, ok := sumNextRun(task.Cron, time.Now()); !ok {
			t.Errorf("任务 %s 的六字段 Cron 应能调度：%q", task.ID, task.Cron)
		}
	}
	aiTags := map[string]bool{"sum-main": true, "main": true}
	has := func(tag string) bool { return aiTags[tag] }
	backend, err := sumResolveBackend(db, db.Tasks[0].AIProvider, true, has)
	if err != nil || backend.own != nil || backend.aiTag != "sum-main" {
		t.Fatalf("任务的 ai 标签应交给 ai：%+v %v", backend, err)
	}
	backend, err = sumResolveBackend(db, "", true, has)
	if err != nil || backend.own != nil || backend.aiTag != "" {
		t.Fatalf("没指定时用 ai 当前的聊天模型：%+v %v", backend, err)
	}
	if _, err := sumResolveBackend(db, "gone", true, has); err == nil {
		t.Fatal("找不到的名称应报错")
	}
	if _, err := sumResolveBackend(db, "", false, has); err == nil {
		t.Fatal("没有任何配置时应报错")
	}
	if last, ok := sumParseTime(db.Tasks[0].LastRunAt); !ok || last.UTC().Hour() != 1 {
		t.Fatalf("RFC3339 的 lastRunAt 读不出：%v", last)
	}
	if last, ok := sumParseTime("1758330000000"); !ok || last.Unix() != 1758330000 {
		t.Fatalf("毫秒时间戳的 lastRunAt 读不出：%v", last)
	}
}

// TestSumResolveOwnProvider 检查 sum 自己的服务商优先，缺 Key 时交给 ai。
func TestSumResolveOwnProvider(t *testing.T) {
	db := sumDefaults()
	db.AIConfig.Providers["a"] = sumProvider{Name: "a", APIKey: "k", Model: "m"}
	db.AIConfig.Providers["empty"] = sumProvider{Name: "empty", Model: "m"}
	db.AIConfig.DefaultProvider = "a"
	none := func(string) bool { return false }
	if backend, err := sumResolveBackend(db, "", true, none); err != nil || backend.own == nil || backend.name != "a" {
		t.Fatalf("got %+v %v", backend, err)
	}
	db.AIConfig.DefaultProvider = "empty"
	if backend, err := sumResolveBackend(db, "", true, none); err != nil || backend.own != nil {
		t.Fatalf("默认服务商缺 Key 时应改用 ai：%+v %v", backend, err)
	}
	if _, err := sumResolveBackend(db, "empty", false, none); err == nil {
		t.Fatal("没有 ai 时缺 Key 应报错")
	}
}

// TestRemoveProvider 检查删除服务商时，用它的任务改回全局默认。
func TestRemoveProvider(t *testing.T) {
	db := sumDefaults()
	db.AIConfig.Providers["a"] = sumProvider{Name: "a"}
	db.AIConfig.Providers["b"] = sumProvider{Name: "b"}
	db.AIConfig.DefaultProvider = "a"
	db.Tasks = []sumTask{{ID: "1", AIProvider: "a"}, {ID: "2", AIProvider: "b"}, {ID: "3", AIProvider: "a"}}
	reset := removeProvider(&db, "a")
	if strings.Join(reset, ",") != "1,3" || db.AIConfig.DefaultProvider != "" || db.Tasks[1].AIProvider != "b" || db.Tasks[0].AIProvider != "" {
		t.Fatalf("got %v %+v", reset, db)
	}
	if _, ok := db.AIConfig.Providers["a"]; ok {
		t.Fatal("服务商没删掉")
	}
}

func TestSumOwnProviderProtocols(t *testing.T) {
	const secret = "test+summary/key"
	tests := []struct {
		kind, model, address, path, authHeader, authValue, tokens, response string
	}{
		{"chat", "relay-model", "/tenant/v1/chat/completions/?project=group", "/tenant/v1/chat/completions", "Authorization", "Bearer " + secret, "max_tokens",
			`{"choices":[{"message":{"content":[{"type":"text","text":"摘要"}]}}]}`},
		{"auto", "gateway-alias", "/tenant/v1/responses?project=group", "/tenant/v1/responses", "Authorization", "Bearer " + secret, "max_output_tokens",
			`{"output_text":"摘要"}`},
		{"auto", "gemini-relay", "/v1beta/openai?project=group", "/v1beta/openai/chat/completions", "Authorization", "Bearer " + secret, "max_tokens",
			`{"choices":[{"message":{"content":"摘要"}}]}`},
		{"responses", "gpt-5", "/tenant/v3/responses?project=group", "/tenant/v3/responses", "Authorization", "Bearer " + secret, "max_output_tokens",
			`{"output_text":"摘要"}`},
		{"auto", "models/gemini-2.5-flash", "/tenant/v1/models/gemini-2.5-flash:generateContent?project=group", "/tenant/v1/models/gemini-2.5-flash:generateContent", "", "", "",
			`{"candidates":[{"content":{"parts":[{"text":"推理","thought":true},{"text":"摘要"}]}}]}`},
		{"anthropic", "claude-sonnet", "/tenant?project=group", "/tenant/v1/messages", "X-Api-Key", secret, "max_tokens",
			`{"content":[{"type":"thinking","thinking":"推理"},{"type":"text","text":"摘要"}]}`},
	}
	for _, test := range tests {
		t.Run(test.kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != test.path || r.URL.Query().Get("project") != "group" {
					t.Errorf("请求地址不对：%s %s", r.Method, r.URL)
				}
				if test.authHeader == "" {
					if r.URL.Query().Get("key") != secret || r.Header.Get("Authorization") != "" {
						t.Error("Gemini 请求认证方式不对")
					}
				} else if r.Header.Get(test.authHeader) != test.authValue || r.URL.Query().Has("key") {
					t.Error("请求认证方式不对")
				}
				if test.kind == "anthropic" && r.Header.Get("Anthropic-Version") != "2023-06-01" {
					t.Error("Anthropic 缺少版本请求头")
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				want := 2000
				if test.kind == "anthropic" {
					want = 8192
				}
				if test.tokens != "" && body[test.tokens] != float64(want) {
					t.Errorf("缺少输出上限：%v", body)
				}
				if test.kind == "responses" && body["store"] != false {
					t.Errorf("Responses 请求应关闭存储：%v", body)
				}
				_, _ = w.Write([]byte(test.response))
			}))
			defer server.Close()
			db := sumDefaults()
			db.AIConfig.Providers["own"] = sumProvider{BaseURL: server.URL + test.address, APIKey: secret, Model: test.model, Type: test.kind}
			db.AIConfig.DefaultProvider = "own"
			backend, err := sumResolveBackend(db, "", false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if output, err := backend.call(context.Background(), db, "消息", "提示"); err != nil || output != "摘要" {
				t.Fatalf("摘要结果不对：%q，%v", output, err)
			}
		})
	}
}

func TestSumSharedProviderLimits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/v1/messages":
			if body["max_tokens"] != float64(8192) {
				t.Errorf("Anthropic 上限不对：%v", body)
			}
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"摘要"}]}`))
		case "/v1/chat/completions":
			if body["max_tokens"] != float64(2000) {
				t.Errorf("聊天接口上限不对：%v", body)
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"摘要"}}]}`))
		default:
			t.Errorf("意外的请求地址：%s", r.URL.Path)
		}
	}))
	defer server.Close()
	a := &app.App{Root: t.TempDir(), Registry: command.New(nil, slog.New(slog.DiscardHandler))}
	defer a.Registry.Abort()
	if err := os.Mkdir(a.DataDir(), 0700); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"configs":{"main":{"url":"%s/v1/messages","key":"k"},"alt":{"url":"%s/v1","key":"k","models":{"chat":"claude-alias"}}},"currentChatTag":"main","currentChatModel":"gateway-alias"}`, server.URL, server.URL)
	if err := os.WriteFile(filepath.Join(a.DataDir(), "ai.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	s := sumService{models: ai.Register(a)}
	db := sumDefaults()
	for _, tag := range []string{"", "alt"} {
		backend, err := s.backend(db, tag)
		if err != nil {
			t.Fatal(err)
		}
		if output, err := backend.call(t.Context(), db, "消息", "提示"); err != nil || output != "摘要" {
			t.Fatalf("共享模型摘要不对：%q，%v", output, err)
		}
	}
}

func TestSumAutoResponsesFallbackUsesChatCompletionLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/chat/completions":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["max_completion_tokens"] != float64(2000) || body["max_tokens"] != nil {
				t.Errorf("o 系列模型的 Chat Completions 输出上限参数不对：%v", body)
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"摘要"}}]}`))
		default:
			t.Errorf("错误的回退地址：%s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	provider := sumProvider{BaseURL: server.URL + "/v1/responses", APIKey: "key", Model: "o3-mini", Type: "auto"}
	if output, err := sumCallAI(context.Background(), "own", provider, "消息", "提示", "auto", "auto", time.Second); err != nil || output != "摘要" {
		t.Fatalf("回退失败：%q，%v", output, err)
	}
}

func TestSumAutoGeminiFallbackUsesLegacyChatPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/relay/v1beta/models/gemini-2.5-flash:generateContent":
			w.WriteHeader(http.StatusNotFound)
		case "/relay/v1/chat/completions":
			if r.URL.Query().Has("key") || r.Header.Get("Authorization") != "Bearer key" {
				t.Error("回退后应使用 OpenAI 认证方式")
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"摘要"}}]}`))
		default:
			t.Errorf("错误的回退地址：%s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	for _, base := range []string{"/relay/v1", "/relay/v1beta"} {
		provider := sumProvider{BaseURL: server.URL + base, APIKey: "key", Model: "gemini-2.5-flash", Type: "auto"}
		if output, err := sumCallAI(context.Background(), "own", provider, "消息", "提示", "auto", "auto", time.Second); err != nil || output != "摘要" {
			t.Fatalf("%s 回退失败：%q，%v", base, output, err)
		}
	}
}

func TestSumSuccessfulStatusWithProviderError(t *testing.T) {
	const secret = "secret-123"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":{"message":"request rejected for secret-123"}}`))
	}))
	defer server.Close()
	for _, kind := range []string{"chat", "gemini"} {
		t.Run(kind, func(t *testing.T) {
			provider := sumProvider{BaseURL: server.URL, APIKey: secret, Model: "model", Type: kind}
			_, err := sumCallAI(context.Background(), "own", provider, "消息", "提示", "auto", "auto", time.Second)
			message, ok := kit.IsUserError(err)
			if !ok || !strings.Contains(message, "request rejected for ***") {
				t.Fatalf("未显示服务商错误：%q，%v", message, err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(message, secret) {
				t.Fatalf("错误泄露密钥：%q，%v", message, err)
			}
		})
	}
}

// TestSumCallAIErrorDetail 检查服务商的错误说明会显示出来，密钥打码。
func TestSumCallAIErrorDetail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "Incorrect API key provided: sk-live-abcdef"}})
	}))
	defer server.Close()
	provider := sumProvider{Name: "a", BaseURL: server.URL, APIKey: "sk-live-abcdef", Model: "gpt-4o", Type: "chat"}
	_, err := sumCallAI(context.Background(), "p", provider, "消息", "提示", "auto", "auto", 5*time.Second)
	message, ok := kit.IsUserError(err)
	if !ok || message != "AI 调用失败：AI 接口返回 HTTP 401：Incorrect API key provided: ***" {
		t.Fatalf("got %q", message)
	}
	if command.Brief(err) != message {
		t.Fatal("定时任务应记下同样的错误说明")
	}
	if !strings.Contains(err.Error(), "stage=response") || strings.Contains(err.Error(), provider.APIKey) {
		t.Fatalf("错误日志缺少阶段或泄露密钥：%v", err)
	}
}

// sum 自己的 Gemini 服务商也保留请求上下文，URL 里的 Key 不进入日志。
func TestSumTransportFailureContext(t *testing.T) {
	secret := "sk+summary/123"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != secret {
			t.Error("请求没有带上测试凭证")
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer server.Close()
	provider := sumProvider{BaseURL: server.URL, APIKey: secret, Model: "gemini-test", Type: "gemini"}
	_, err := sumCallAI(context.Background(), "summary-api", provider, "消息", "提示", "auto", "auto", time.Second)
	if err == nil {
		t.Fatal("应当返回传输失败")
	}
	for _, want := range []string{`tag="summary-api"`, `model="gemini-test"`, "stream=false", "responses=false", "timeout=1s", "took=", "stage=response_headers", "EOF"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误缺少 %q：%v", want, err)
		}
	}
	message, _ := kit.IsUserError(err)
	for _, private := range []string{secret, url.QueryEscape(secret), server.URL} {
		if strings.Contains(err.Error(), private) || strings.Contains(message, private) {
			t.Errorf("日志或聊天泄露请求信息：%v / %s", err, message)
		}
	}
}

// TestSumTimeout 检查超时的换算：毫秒原样，10-300 视为秒。
func TestSumTimeout(t *testing.T) {
	db := sumDefaults()
	for value, want := range map[int]time.Duration{60000: time.Minute, 120: 2 * time.Minute, 0: time.Minute} {
		db.AIConfig.DefaultTimeout = value
		if got := sumTimeout(db); got != want {
			t.Errorf("%d: got %v", value, got)
		}
	}
	if pushTarget(db, sumTask{}) != "me" {
		t.Fatal("没有推送目标时应推到收藏夹")
	}
	db.DefaultPushTarget = "@channel"
	if pushTarget(db, sumTask{}) != "@channel" || pushTarget(db, sumTask{PushTarget: "-100"}) != "-100" {
		t.Fatal("推送目标的优先级不对")
	}
}

// TestSumLegacyPrompt 检查存着的旧内置提示词换成新的 Markdown 版，自定义的不动。
func TestSumLegacyPrompt(t *testing.T) {
	db := sumDefaults()
	db.AIConfig.DefaultPrompt = sumLegacyPrompt
	db.Tasks = []sumTask{{ID: "1", AIPrompt: sumLegacyPrompt}, {ID: "2", AIPrompt: "自定义"}}
	db.normalize()
	if db.AIConfig.DefaultPrompt != sumDefaultPrompt || db.Tasks[0].AIPrompt != "" || db.Tasks[1].AIPrompt != "自定义" {
		t.Fatalf("迁移不对：%q %+v", db.AIConfig.DefaultPrompt[:20], db.Tasks)
	}
}

// TestSumResultHTML 检查普通消息版：Markdown 的栏目标题只加粗、要点折进可展开的引用；
// 旧提示词写的 Telegram HTML 原样保留；spoiler 时整段折起来，不嵌套引用。
func TestSumResultHTML(t *testing.T) {
	at := time.Date(2026, 10, 24, 9, 30, 0, 0, time.Local)
	markdown := sumResult{title: "群<1>", at: at, output: "### 📌 本次摘要\n概括 [来源](https://t.me/c/1/2)\n\n### 💬 主要话题\n- 要点 `v1.2` [来源](https://t.me/c/1/3)"}
	want := "🧾 <b>群组消息摘要</b>\n群&lt;1&gt; · 2026-10-24 09:30\n\n<b>📌 本次摘要</b>\n\n概括 <a href=\"https://t.me/c/1/2\">来源</a>\n\n" +
		"<b>💬 主要话题</b>\n\n<blockquote expandable>• 要点 <code>v1.2</code> <a href=\"https://t.me/c/1/3\">来源</a></blockquote>"
	if got := markdown.html(); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	legacy := sumResult{title: "群", at: at, output: "<b>💬 主要话题</b>\n<blockquote expandable>• 要点 <a href=\"https://t.me/c/1/3\">来源</a></blockquote>"}
	if got := legacy.html(); !strings.HasSuffix(got, "<b>💬 主要话题</b>\n\n<blockquote expandable>• 要点 <a href=\"https://t.me/c/1/3\">来源</a></blockquote>") {
		t.Fatalf("旧版 HTML 输出没保留：%q", got)
	}
	markdown.spoiler = true
	folded := markdown.html()
	if strings.Count(folded, "<blockquote") != 1 || !strings.HasSuffix(folded, "</blockquote>") {
		t.Fatalf("spoiler 时应整段折起来且不嵌套：%q", folded)
	}
	for _, html := range []string{want, legacy.html(), folded} {
		if _, _, err := bot.ParseHTML(html); err != nil {
			t.Fatalf("HTML 无效：%v\n%s", err, html)
		}
	}
}

// TestSumResultRich 检查 Rich Message 版：没有 Premium 时不发；有时栏目是真正的标题和列表，
// spoiler 时每个栏目折成详情块。
func TestSumResultRich(t *testing.T) {
	result := sumResult{title: "群", at: time.Now(), output: "### 📌 本次摘要\n概括\n\n### 💬 主要话题\n- 要点"}
	if _, ok := result.rich(bot.FromAPI(nil, bot.NewPeerCache(), &tg.User{ID: 1}, nil)); ok {
		t.Fatal("没有 Premium 不该发 Rich Message")
	}
	premium := bot.FromAPI(nil, bot.NewPeerCache(), &tg.User{ID: 1, Premium: true}, nil)
	blocks, ok := result.rich(premium)
	if !ok || len(blocks) != 5 {
		t.Fatalf("块数不对：%d %v", len(blocks), ok)
	}
	if _, isHeading := blocks[3].(*tg.PageBlockHeading3); !isHeading {
		t.Fatalf("栏目应该是三级标题：%T", blocks[3])
	}
	if _, isList := blocks[4].(*tg.PageBlockList); !isList {
		t.Fatalf("要点应该是列表：%T", blocks[4])
	}
	result.spoiler = true
	folded, _ := result.rich(premium)
	if len(folded) != 3 {
		t.Fatalf("spoiler 时应是标题段落加两个详情块：%d", len(folded))
	}
	for _, block := range folded[1:] {
		if _, isDetails := block.(*tg.PageBlockDetails); !isDetails {
			t.Fatalf("栏目没有折起来：%T", block)
		}
	}
	var buffer bin.Buffer
	if err := (&tg.InputRichMessage{Blocks: folded}).Encode(&buffer); err != nil {
		t.Fatalf("编码失败：%v", err)
	}
}

func TestSumGeminiURLKeyOnChatFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tenant") != "abc" {
			t.Error("missing tenant")
		}
		switch r.URL.Path {
		case "/v1beta/models/gemini-relay:generateContent":
			if r.URL.Query().Get("key") != "url-secret" {
				t.Error("wrong Gemini key")
			}
			w.WriteHeader(404)
		case "/v1/chat/completions":
			if r.URL.Query().Has("key") || r.Header.Get("Authorization") != "Bearer other-key" {
				t.Error("wrong Chat credentials")
			}
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid other-key"}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	p := sumProvider{BaseURL: server.URL + "/v1?key=url-secret&tenant=abc", APIKey: "other-key", Model: "gemini-relay", Type: "auto"}
	_, err := sumCallAI(t.Context(), "own", p, "消息", "提示", "auto", "auto", time.Second)
	message, ok := kit.IsUserError(err)
	if !ok || !strings.Contains(message, "invalid ***") || strings.Contains(err.Error(), "url-secret") {
		t.Fatalf("error: %v", err)
	}
}

func TestSumHistoryAdvancesPastServiceMessages(t *testing.T) {
	calls := 0
	rpc := telegram.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		req := in.(*tg.MessagesGetHistoryRequest)
		var batch []tg.MessageClass
		switch calls {
		case 0:
			for i := 200; i > 100; i-- {
				batch = append(batch, &tg.MessageService{ID: i})
			}
		case 1:
			if req.OffsetID != 101 {
				t.Fatalf("second page offset = %d", req.OffsetID)
			}
			batch = []tg.MessageClass{&tg.Message{ID: 100, Message: "older text", Date: 1}}
		default:
			t.Fatalf("unexpected page %d", calls)
		}
		calls++
		out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: batch}
		return nil
	})
	client := bot.FromAPI(tg.NewClient(rpc), bot.NewPeerCache(), &tg.User{ID: 1}, nil)
	rows, _, err := (&sumService{}).readMessages(context.Background(), client, "me", 0, 100, 0)
	if err != nil || len(rows) != 1 || rows[0].Content != "older text" || rows[0].Link != "" {
		t.Fatalf("rows = %+v, err = %v", rows, err)
	}
}

func TestSumSourceLinks(t *testing.T) {
	channel := &tg.PeerChannel{ChannelID: 42}
	for _, tc := range []struct {
		peer           tg.PeerClass
		username, want string
	}{
		{channel, "public", "https://t.me/public/7"},
		{channel, "", "https://t.me/c/42/7"},
		{&tg.PeerChat{ChatID: 42}, "", ""},
		{&tg.PeerUser{UserID: 42}, "", ""},
	} {
		link := sumMessageLink(tc.peer, 7, tc.username)
		if link != tc.want {
			t.Errorf("link for %T = %q, want %q", tc.peer, link, tc.want)
		}
		text := sumFormatMessages([]sumMessage{{Text: "hello", Link: link, URLs: []string{"https://example.com"}, FileName: "a.txt"}})
		if !strings.Contains(text, "a.txt") || !strings.Contains(text, "https://example.com") || strings.Contains(text, "]()") || (link != "" && strings.Count(text, link) != 3) {
			t.Fatal(text)
		}
	}
}

func TestSumFailedConfigWriteKeepsSchedule(t *testing.T) {
	for _, action := range []string{"disable", "del", "reorder"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sum.json")
			s := &sumService{store: store.New(path, sumDefaults), cron: cron.New(cron.WithParser(sumCronParser)), entries: map[string]cron.EntryID{}}
			task := sumTask{ID: "7", Cron: "0 * * * *"}
			if err := s.update(func(db *sumDB) error { db.Tasks = []sumTask{task}; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := s.register(task); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			inv := &command.Invocation{Args: []string{action, "7"}}
			var err error
			if action == "reorder" {
				err = s.reorder(context.Background(), inv)
			} else {
				err = s.toggle(context.Background(), inv, action)
			}
			if err == nil || len(s.cron.Entries()) != 1 || s.entries["7"] == 0 {
				t.Fatalf("schedule = %+v after failed %s: %v", s.entries, action, err)
			}
		})
	}
}
