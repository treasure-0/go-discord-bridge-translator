package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestMaskRestoreKeepsDiscordSyntax(t *testing.T) {
	in := "привет <@123> смотри https://x.com/a?b=1&c=2 и `code` <:pepe:42> <t:1700000000:R>"
	m := mask(in)
	rendered := m.render(true)
	if strings.Contains(rendered, "<@123>") || strings.Contains(rendered, "https://") {
		t.Fatalf("protected parts leaked into translator input: %q", rendered)
	}
	// Simulate a translator that keeps tags but reorders text.
	out := strings.NewReplacer("привет", "hi", "смотри", "look", " и ", " and ").Replace(rendered)
	got := m.restore(out, true)
	want := "hi <@123> look https://x.com/a?b=1&c=2 and `code` <:pepe:42> <t:1700000000:R>"
	if got != want {
		t.Fatalf("restore:\n got %q\nwant %q", got, want)
	}
}

func TestRestoreAppendsDroppedFragments(t *testing.T) {
	m := mask("смотри https://example.com")
	got := m.restore("look", false)
	if got != "look https://example.com" {
		t.Fatalf("got %q", got)
	}
}

func TestRestoreUnescapesDeepLText(t *testing.T) {
	m := mask("a < b & c")
	if got := m.restore(m.render(true), true); got != "a < b & c" {
		t.Fatalf("got %q", got)
	}
}

func TestNeedsTranslation(t *testing.T) {
	cases := map[string]bool{
		"привет":                     true,
		"😂😂":                         false,
		"https://example.com <@1>":   false,
		"```go\nfunc main() {}\n```": false,
		"lol https://x.com":          true,
		"":                           false,
	}
	for in, want := range cases {
		if got := needsTranslation(in); got != want {
			t.Errorf("needsTranslation(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestSplitMessage(t *testing.T) {
	body := strings.Repeat("слово ", 700) // ~4200 chars
	chunks := splitMessage("> quote\n", body, discordLimit)
	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(chunks))
	}
	if !strings.HasPrefix(chunks[0], "> quote\n") {
		t.Fatal("prefix must stay in the first chunk")
	}
	for i, c := range chunks {
		if utf16Len(c) > discordLimit {
			t.Fatalf("chunk %d too long: %d", i, utf16Len(c))
		}
		if strings.HasPrefix(c, "лово") {
			t.Fatalf("chunk %d cut mid-word", i)
		}
	}
	if got := splitMessage("", "short", discordLimit); len(got) != 1 || got[0] != "short" {
		t.Fatalf("short message: %q", got)
	}
}

func TestSnippetIsLinkSafe(t *testing.T) {
	s := snippet("look [here](http://x) **bold**\nnext <@1>", 80)
	if strings.ContainsAny(s, "[]()*\n") {
		t.Fatalf("unsafe snippet %q", s)
	}
}

func TestWebhookName(t *testing.T) {
	if n := webhookName("DiscordFan"); strings.Contains(strings.ToLower(n), "discord") {
		t.Fatalf("banned word left in %q", n)
	}
	if n := webhookName("   "); n != "user" {
		t.Fatalf("empty name -> %q", n)
	}
}

func TestStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.json")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Put(Record{SourceID: "10", TargetIDs: []string{"20", "21"}, Author: "A"})
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := s2.ByTarget("21"); !ok || r.SourceID != "10" {
		t.Fatalf("ByTarget after reload: %+v %v", r, ok)
	}
	s2.Delete("10")
	if _, ok := s2.ByTarget("20"); ok {
		t.Fatal("delete must drop reverse index")
	}
}

func TestStorePrunesOldest(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "m.json"))
	s.maxRecords = 8
	for _, id := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"} {
		s.Put(Record{SourceID: id})
	}
	if _, ok := s.BySource("1"); ok {
		t.Fatal("oldest record should be pruned")
	}
	if _, ok := s.BySource("10"); !ok {
		t.Fatal("newest record must stay")
	}
}

type fakeTr struct {
	name string
	err  error
	out  string
	hits int
}

func (f *fakeTr) Name() string { return f.name }
func (f *fakeTr) Translate(context.Context, string, string, Lang) (Result, error) {
	f.hits++
	return Result{Text: f.out}, f.err
}

func TestFallbackSkipsRateLimitedProvider(t *testing.T) {
	a := &fakeTr{name: "a", err: errRateLimited}
	b := &fakeTr{name: "b", out: "ok"}
	f := NewFallback(a, b)
	for i := 0; i < 3; i++ {
		out, err := f.Translate(context.Background(), "x", "", LangEN)
		if err != nil || out.Text != "ok" {
			t.Fatalf("got %+v %v", out, err)
		}
	}
	if a.hits != 1 {
		t.Fatalf("rate-limited provider should be on cooldown, hits=%d", a.hits)
	}
}

func TestFallbackAllFail(t *testing.T) {
	f := NewFallback(&fakeTr{name: "a", err: errors.New("boom")})
	if _, err := f.Translate(context.Background(), "x", "", LangEN); err == nil {
		t.Fatal("expected error")
	}
}

func TestReplyPrefixPointsAtCounterpart(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "m.json"))
	// Original "100" in RU was translated to "200" in INT.
	s.Put(Record{SourceID: "100", SourceChannel: "ru", TargetChannel: "int", TargetIDs: []string{"200"},
		Author: "Vasya", SourceText: "привет", TargetText: "hi"})
	b := &Bridge{store: s, routes: map[string]Route{"ru": {Target: "int", Lang: LangEN}, "int": {Target: "ru", Lang: LangRU}}}

	// Someone in RU replies to the original -> quote links to the translation in INT.
	m := &discordgo.Message{GuildID: "g", ChannelID: "ru", MessageReference: &discordgo.MessageReference{},
		ReferencedMessage: &discordgo.Message{ID: "100", ChannelID: "ru"}}
	got := b.replyPrefix(m, b.routes["ru"])
	if !strings.Contains(got, "/g/int/200") || !strings.Contains(got, "hi") || !strings.Contains(got, "Vasya") {
		t.Fatalf("reply to original: %q", got)
	}

	// Someone in INT replies to the translation -> quote links back to the original in RU.
	m = &discordgo.Message{GuildID: "g", ChannelID: "int", MessageReference: &discordgo.MessageReference{},
		ReferencedMessage: &discordgo.Message{ID: "200", ChannelID: "int"}}
	got = b.replyPrefix(m, b.routes["int"])
	if !strings.Contains(got, "/g/ru/100") || !strings.Contains(got, "привет") {
		t.Fatalf("reply to translation: %q", got)
	}
}

func TestFallbackUsesProviderCooldown(t *testing.T) {
	a := &fakeTr{name: "a", err: &limitError{msg: "quota", cooldown: time.Hour}}
	b := &fakeTr{name: "b", out: "ok"}
	f := NewFallback(a, b)
	_, name, err := f.TranslateNamed(context.Background(), "x", "", LangEN)
	if err != nil || name != "b" {
		t.Fatalf("got %q %v", name, err)
	}
	f.mu.Lock()
	until := f.skipUntil["a"]
	f.mu.Unlock()
	if time.Until(until) < 50*time.Minute {
		t.Fatalf("expected ~1h cooldown, got %s", time.Until(until))
	}
	if !errors.Is(&limitError{}, errRateLimited) {
		t.Fatal("limitError must match errRateLimited")
	}
}

func TestHumanIntAndNilNotifier(t *testing.T) {
	if got := humanInt(2000000); got != "2 000 000" {
		t.Fatalf("humanInt: %q", got)
	}
	var n *Notifier
	n.Alert("x", time.Minute, "nil notifier must be a no-op")
}

func TestOpsCrashRebootAndUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ops.json")
	o, _ := OpenOps(path)
	boot := time.Now().Add(-48 * time.Hour)
	if o.Start(time.Now(), boot) {
		t.Fatal("first start is not a crash")
	}
	o.Add("azure", "chars", 1500)
	o.Add("azure", "chars", 500)
	o.Flush() // process dies here without Stop()

	o2, _ := OpenOps(path)
	if !o2.Start(time.Now(), boot.Add(time.Hour)) { // and the server rebooted
		t.Fatal("expected crash to be detected")
	}
	kinds := map[string]bool{}
	for _, e := range o2.EventsBetween(time.Now().Add(-72*time.Hour), time.Now().Add(time.Minute)) {
		kinds[e.Kind] = true
	}
	if !kinds[EvCrash] || !kinds[EvReboot] {
		t.Fatalf("events: %v", kinds)
	}
	if got := o2.MonthSum("azure", "chars"); got != 2000 {
		t.Fatalf("usage after reload: %d", got)
	}
	o2.Stop()
	o2.Flush()
	o3, _ := OpenOps(path)
	if o3.Start(time.Now(), boot.Add(time.Hour)) {
		t.Fatal("clean shutdown must not count as a crash")
	}
}

func TestReportBuild(t *testing.T) {
	o, _ := OpenOps(filepath.Join(t.TempDir(), "ops.json"))
	o.Start(time.Now(), time.Time{})
	o.Add("bridge", "messages", 5)
	o.Add("azure", "requests", 4)
	o.Add("azure", "chars", 321)
	o.Add("gemini", "tokens", 77)
	o.Record(EvError, "deepl: status 503")
	o.Record(EvError, "deepl: status 503")
	o.Record(EvCrash, "Бот аварийно остановился")
	r, err := NewReporter(nil, o, nil, []string{"azure", "deepl", "gemini"}, "Europe/Berlin", "09:00")
	if err != nil {
		t.Fatal(err)
	}
	txt := r.Build(time.Now().Add(-24*time.Hour), time.Now()) // "to" = now must include the current hour
	for _, want := range []string{"Переслано всего: 5", "символов: 321", "токенов: 77", "×2", "deepl: status 503", "аварийно"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("report misses %q:\n%s", want, txt)
		}
	}
	slot := r.lastSlot(time.Date(2026, 11, 11, 8, 59, 0, 0, r.loc))
	if slot.Day() != 10 || slot.Hour() != 9 {
		t.Fatalf("lastSlot before 9:00 must be yesterday 9:00, got %v", slot)
	}
	if _, err := NewReporter(nil, o, nil, nil, "Europe/Berlin", "25:00"); err == nil {
		t.Fatal("bad time must be rejected")
	}
}

func TestAzureTranslateAndQuota(t *testing.T) {
	var gotRegion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRegion = r.Header.Get("Ocp-Apim-Subscription-Region")
		if r.URL.Query().Get("to") == "ru" {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":403001,"message":"free quota exceeded"}}`))
			return
		}
		var body []map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		out := strings.Replace(body[0]["Text"], "привет", "hello", 1)
		json.NewEncoder(w).Encode([]map[string]any{{"detectedLanguage": map[string]any{"language": "ru"}, "translations": []map[string]string{{"text": out}}}})
	}))
	defer srv.Close()
	ops, _ = OpenOps(filepath.Join(t.TempDir(), "ops.json"))
	defer func() { ops = nil }()
	f := NewFallback(NewAzure("k", "westeurope", 100))
	a := f.chain[0].(*Azure)
	a.endpoint = srv.URL
	out, err := f.Translate(context.Background(), "привет <@1> https://x.y/?a=1&b=2", "", LangEN)
	if err != nil || out.Text != "hello <@1> https://x.y/?a=1&b=2" || out.Lang != "ru" {
		t.Fatalf("got %+v %v", out, err)
	}
	if used, _, _ := a.Usage(context.Background()); gotRegion != "westeurope" || used == 0 {
		t.Fatalf("region %q, usage %d", gotRegion, used)
	}
	_, err = a.Translate(context.Background(), "hi", "", LangRU)
	var le *limitError
	if !errors.As(err, &le) || le.cooldown < time.Hour {
		t.Fatalf("expected long cooldown on quota error, got %v", err)
	}
}

func TestGroqTranslateAndRateLimit(t *testing.T) {
	var gotBody map[string]any
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls > 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"rate limit"}}`))
			return
		}
		json.NewDecoder(r.Body).Decode(&gotBody)
		msgs := gotBody["messages"].([]any)
		user := msgs[1].(map[string]any)["content"].(string)
		out := strings.Replace(user, "кек, имхо", "lol, imo", 1)
		reply, _ := json.Marshal(map[string]string{"lang": "ru", "translation": out})
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": string(reply)}}},
			"usage":   map[string]int{"total_tokens": 42},
		})
	}))
	defer srv.Close()
	g := NewGroq("k", "openai/gpt-oss-120b")
	g.endpoint = srv.URL
	out, err := g.Translate(context.Background(), "кек, имхо <@5>", "", LangEN)
	if err != nil || out.Text != "lol, imo <@5>" || out.Lang != "ru" {
		t.Fatalf("got %+v %v", out, err)
	}
	if gotBody["response_format"] == nil || gotBody["reasoning_effort"] != "low" || !strings.Contains(gotBody["messages"].([]any)[0].(map[string]any)["content"].(string), "slang") {
		t.Fatalf("request: %v", gotBody)
	}
	_, err = g.Translate(context.Background(), "x", "", LangEN)
	var le *limitError
	if !errors.As(err, &le) || le.cooldown != 8*time.Second {
		t.Fatalf("expected Retry-After based cooldown, got %v", err)
	}
}

func TestParseLLM(t *testing.T) {
	r := parseLLM(`{"lang":"EN","langs":["en","RU"],"trivial":false,"translation":"Что если я вставлю русский"}`)
	if r.Text != "Что если я вставлю русский" || r.Lang != "en" || len(r.Langs) != 2 || r.Langs[1] != "ru" || r.Trivial {
		t.Fatalf("mixed: %+v", r)
	}
	if r := parseLLM("```json\n{\"lang\":\"pt-BR\",\"translation\":\"oi\"}\n```"); r.Text != "oi" || r.Lang != "pt" {
		t.Fatalf("fenced: %+v", r)
	}
	if r := parseLLM("just text"); r.Text != "just text" || r.Lang != "" {
		t.Fatalf("plain: %+v", r)
	}
}

func TestNeedsLocalCopy(t *testing.T) {
	en := Route{Target: "ru", Lang: LangRU, Local: LangEN}
	cases := []struct {
		name string
		text string
		res  Result
		want bool
		lang string
	}{
		{"mixed, English dominates", "One two Теперь должно работать", Result{Lang: "en", Langs: []string{"en", "ru"}}, true, "ru"},
		{"short foreign phrase", "Hablas español", Result{Lang: "es", Langs: []string{"es"}}, true, "es"},
		{"local language", "how many words do i need", Result{Lang: "en", Langs: []string{"en"}}, false, ""},
		{"trivial filler", "gg wp", Result{Lang: "en", Langs: []string{"en"}, Trivial: true}, false, ""},
		{"foreign but trivial", "danke", Result{Lang: "de", Langs: []string{"de"}, Trivial: true}, false, ""},
		{"machine translation, foreign", "Parlez-vous français", Result{Lang: "fr"}, true, "fr"},
		{"machine translation, one word", "danke", Result{Lang: "de"}, false, ""},
		{"unknown", "hmm", Result{Lang: "und"}, false, ""},
	}
	for _, c := range cases {
		got, lang := needsLocalCopy(c.text, c.res, en)
		if got != c.want || lang != c.lang {
			t.Errorf("%s: got %v %q, want %v %q", c.name, got, lang, c.want, c.lang)
		}
	}
	ru := Route{Target: "int", Lang: LangEN, Local: LangRU}
	if got := localCopyText("de", ru, "Сегодня нет времени"); got != "🌐 **DE → RU:** Сегодня нет времени" {
		t.Fatalf("localCopyText: %q", got)
	}
}

func TestReplyToLocalCopyPointsAtTranslation(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "m.json"))
	s.Put(Record{SourceID: "100", SourceChannel: "ru", TargetChannel: "int", TargetIDs: []string{"200"},
		LocalID: "300", Author: "Hans", TargetText: "no time today"})
	b := &Bridge{store: s, routes: map[string]Route{"ru": {Target: "int", Lang: LangEN, Local: LangRU}}}
	m := &discordgo.Message{GuildID: "g", ChannelID: "ru", MessageReference: &discordgo.MessageReference{},
		ReferencedMessage: &discordgo.Message{ID: "300", ChannelID: "ru"}}
	if got := b.replyPrefix(m, b.routes["ru"]); !strings.Contains(got, "/g/int/200") {
		t.Fatalf("reply to local copy: %q", got)
	}
}

func TestConnMonitorJournalsDisconnects(t *testing.T) {
	ops, _ = OpenOps(filepath.Join(t.TempDir(), "ops.json"))
	defer func() { ops = nil }()
	c := NewConnMonitor(nil, time.Minute)
	t0 := time.Now()
	// Routine: Discord sends Op 7, the library resumes in 3 s.
	c.libraryLog(t0, "Closing and reconnecting in response to Op7")
	c.down(t0)
	c.libraryLog(t0.Add(time.Second), "sending resume packet to gateway")
	c.up(t0.Add(3 * time.Second))
	// Outage: socket dies, reconnect fails, new session after 5 min.
	t1 := t0.Add(time.Hour)
	c.libraryLog(t1, "error reading from gateway wss://gateway.discord.gg websocket, websocket: close 1006 (abnormal closure): unexpected EOF")
	c.down(t1)
	c.libraryLog(t1.Add(time.Minute), "error reconnecting to gateway, dial tcp: lookup gateway.discord.gg: i/o timeout")
	c.up(t1.Add(5 * time.Minute))

	from, to := t0.Add(-time.Hour), t0.Add(3*time.Hour)
	if r, o := ops.Sum("discord", "reconnects", from, to), ops.Sum("discord", "outages", from, to); r != 2 || o != 1 {
		t.Fatalf("reconnects=%d outages=%d", r, o)
	}
	evs := ops.EventsBetween(from, to)
	if len(evs) != 2 {
		t.Fatalf("events: %+v", evs)
	}
	if !strings.Contains(evs[0].Reason, "Op 7") || !strings.Contains(evs[0].Text, "resume") {
		t.Fatalf("routine: %+v", evs[0])
	}
	if !strings.Contains(evs[1].Reason, "1006") || !strings.Contains(evs[1].Text, "новая сессия") || !strings.Contains(evs[1].Text, "i/o timeout") {
		t.Fatalf("outage: %+v", evs[1])
	}
	r, _ := NewReporter(nil, ops, nil, nil, "Europe/Berlin", "09:00")
	txt := r.Build(from, to)
	for _, want := range []string{"Отключений: 2 (из них дольше минуты: 1)", "Отвал:", "восстановление:", "перерыв 5 мин 0 с", "ОБРЫВ", "Причина: Discord закрыл соединение, код 1006"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("report misses %q:\n%s", want, txt)
		}
	}
	if s := serverSnapshot(); !strings.Contains(s, "Память") {
		t.Fatalf("snapshot: %q", s)
	}
}

func TestLeftoverWords(t *testing.T) {
	if got := leftoverWords(`Теперь должно работать: what is the limit <x i="0"/> gg`, LangRU); strings.Join(got, ",") != "what,is,the,limit" {
		t.Fatalf("ru: %v", got)
	}
	if got := leftoverWords("Now it should work, кек", LangEN); len(got) != 1 || got[0] != "кек" {
		t.Fatalf("en: %v", got)
	}
	if got := leftoverWords("Всё переведено, afk на 5 минут", LangRU); len(got) != 0 {
		t.Fatalf("clean: %v", got)
	}
}

func TestGroqRetriesLeftoverWords(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		tr := "Теперь должно работать: what is the limit"
		if calls == 2 {
			if n := len(body["messages"].([]any)); n != 4 {
				t.Errorf("retry should include the previous answer and a correction, got %d messages", n)
			}
			tr = "Теперь должно работать: какой лимит?"
		}
		reply, _ := json.Marshal(map[string]any{"lang": "ru", "langs": []string{"ru", "en"}, "translation": tr})
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": string(reply)}}}})
	}))
	defer srv.Close()
	g := NewGroq("k", "qwen/qwen3.8-27b")
	g.endpoint = srv.URL
	res, err := g.Translate(context.Background(), "Теперь должно работать what is the limit", "", LangRU)
	if err != nil || res.Text != "Теперь должно работать: какой лимит?" || calls != 2 || len(res.Langs) != 2 {
		t.Fatalf("got %+v %v calls=%d", res, err, calls)
	}
}

const epicSample = `{"data":{"Catalog":{"searchStore":{"elements":[
 {"id":"g1","title":"Shogun Showdown","description":"Roguelike","productSlug":"shogun-showdown",
  "keyImages":[{"type":"Thumbnail","url":"https://img/t.jpg"},{"type":"OfferImageWide","url":"https://img/w.jpg"}],
  "catalogNs":{"mappings":[{"pageSlug":"shogun-showdown-1a2b","pageType":"productHome"}]},
  "price":{"totalPrice":{"originalPrice":1499,"discountPrice":0,"fmtPrice":{"originalPrice":"€14.99"}}},
  "promotions":{"promotionalOffers":[{"promotionalOffers":[{"startDate":"2026-12-17T16:00:00.000Z","endDate":"2026-12-24T16:00:00.000Z","discountSetting":{"discountPercentage":0}}]}],"upcomingPromotionalOffers":[]}},
 {"id":"g2","title":"Discounted Game","productSlug":"disc",
  "price":{"totalPrice":{"originalPrice":3999,"discountPrice":799,"fmtPrice":{"originalPrice":"€39.99"}}},
  "promotions":{"promotionalOffers":[{"promotionalOffers":[{"startDate":"2026-12-10T16:00:00.000Z","endDate":"2026-12-24T16:00:00.000Z","discountSetting":{"discountPercentage":20}}]}],"upcomingPromotionalOffers":[]}},
 {"id":"g3","title":"Next Week Game","productSlug":"next-week/home",
  "price":{"totalPrice":{"originalPrice":2999,"discountPrice":2999,"fmtPrice":{"originalPrice":"€29.99"}}},
  "promotions":{"promotionalOffers":[],"upcomingPromotionalOffers":[{"promotionalOffers":[{"startDate":"2026-12-24T16:00:00.000Z","endDate":"2026-12-31T16:00:00.000Z","discountSetting":{"discountPercentage":0}}]}]}},
 {"id":"g4","title":"Mystery Game 2","productSlug":"[]","price":{"totalPrice":{"originalPrice":0,"discountPrice":0}},
  "promotions":{"promotionalOffers":[{"promotionalOffers":[{"startDate":"2026-12-17T16:00:00.000Z","endDate":"2026-12-24T16:00:00.000Z","discountSetting":{"discountPercentage":0}}]}]}},
 {"id":"g5","title":"No Promo","promotions":null}
]}}}}`

func TestParseEpic(t *testing.T) {
	var resp epicResponse
	if err := json.Unmarshal([]byte(epicSample), &resp); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC)
	cur, next := parseEpic(resp, now)
	if len(cur) != 1 || cur[0].Title != "Shogun Showdown" {
		t.Fatalf("current: %+v", cur)
	}
	g := cur[0]
	if g.URL != "https://store.epicgames.com/p/shogun-showdown-1a2b" || g.Image != "https://img/w.jpg" || g.WorthText != "€14.99" ||
		g.End.Format("2006-01-02") != "2026-12-24" || !strings.HasPrefix(g.Key, "epic:g1:") {
		t.Fatalf("game: %+v", g)
	}
	if len(next) != 1 || next[0].Title != "Next Week Game" || next[0].URL != "https://store.epicgames.com/p/next-week" {
		t.Fatalf("upcoming: %+v", next)
	}
}

func TestParseGamerPower(t *testing.T) {
	list := []gamerPowerGiveaway{
		{ID: 7, Title: "Cool Game (Steam) Giveaway", Worth: "$9.99", Type: "Game", Platforms: "PC, Steam", Status: "Active",
			EndDate: "2026-12-25 23:59:00", OpenURL: "https://www.gamerpower.com/open/cool-game", Image: "https://img/c.jpg"},
		{ID: 8, Title: "Old Game", Type: "Game", Platforms: "PC, Steam", Status: "Active", EndDate: "2026-12-01 00:00:00"},
		{ID: 9, Title: "Some DLC", Type: "DLC", Platforms: "PC, Steam", Status: "Active"},
		{ID: 10, Title: "GOG thing", Type: "Game", Platforms: "PC, GOG", Status: "Active"},
		{ID: 11, Title: "Endless (Steam)", Worth: "N/A", Type: "Game", Platforms: "Steam", Status: "Active", EndDate: "N/A"},
	}
	got := parseGamerPower(list, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	if len(got) != 2 {
		t.Fatalf("got %d: %+v", len(got), got)
	}
	if got[0].Title != "Cool Game" || got[0].WorthText != "$9.99" || got[0].Key != "gp:7" || got[0].End.Day() != 25 {
		t.Fatalf("first: %+v", got[0])
	}
	if got[1].Title != "Endless" || got[1].WorthText != "" || !got[1].End.IsZero() {
		t.Fatalf("second: %+v", got[1])
	}
	if !strings.Contains(got[0].Source, "gamerpower.com") {
		t.Fatal("GamerPower attribution is required")
	}
	for in, want := range map[string]string{
		"Vampire Party (Steam) Giveaway":      "Vampire Party",
		"Breathedge (Steam) Key Giveaway":     "Breathedge",
		"Dwarven Realms (Steam) Key Giveaway": "Dwarven Realms",
		"Giveaway Simulator (Steam)":          "Giveaway Simulator",
	} {
		if got := cleanGiveawayTitle(in); got != want {
			t.Errorf("cleanGiveawayTitle(%q) = %q, want %q", in, got, want)
		}
	}
	keyed := parseGamerPower([]gamerPowerGiveaway{
		{ID: 1, Title: "Breathedge (Steam) Key Giveaway", Type: "Game", Platforms: "PC, Steam", Status: "Active"},
		{ID: 2, Title: "Some Game (Steam) Giveaway", Type: "Game", Platforms: "PC, Steam", Status: "Active",
			Instructions: "1. Sign up on the partner site\n2. Redeem your key on Steam"},
		{ID: 3, Title: "Kept Game (Steam) Giveaway", Type: "Game", Platforms: "PC, Steam", Status: "Active",
			Instructions: "Click Get Giveaway, then Add to Account on the Steam store page"},
	}, time.Now())
	if len(keyed) != 1 || keyed[0].Key != "gp:3" {
		t.Fatalf("partner key giveaways must be skipped: %+v", keyed)
	}
}

func TestFreeGamesCheckPostsOnceWithEveryone(t *testing.T) {
	epic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.ReplaceAll(strings.ReplaceAll(epicSample, "2026-12-17T16", time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15")),
			"2026-12-24T16", time.Now().Add(48*time.Hour).UTC().Format("2006-01-02T15"))))
	}))
	defer epic.Close()
	gp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusCreated) }))
	defer gp.Close()

	var posts []map[string]any
	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		posts = append(posts, body)
		w.Write([]byte(`{"id":"1"}`))
	}))
	defer discord.Close()
	oldAPI := discordgo.EndpointAPI
	discordgo.EndpointChannels = discord.URL + "/channels/"
	defer func() { discordgo.EndpointChannels = oldAPI + "channels/" }()

	s, _ := discordgo.New("Bot x")
	f, err := NewFreeGames(s, FreeGamesConfig{ChannelID: "c1", Country: "DE", Interval: time.Hour}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.epicURL, f.gamerPowerURL = epic.URL, gp.URL
	f.check(context.Background())
	f.check(context.Background()) // second check must not repost
	if len(posts) != 1 {
		t.Fatalf("expected exactly one post, got %d", len(posts))
	}
	p := posts[0]
	if !strings.HasPrefix(p["content"].(string), "@everyone") {
		t.Fatalf("content: %v", p["content"])
	}
	am := p["allowed_mentions"].(map[string]any)["parse"].([]any)
	if len(am) != 1 || am[0] != "everyone" {
		t.Fatalf("allowed mentions: %v", am)
	}
	if n := len(p["embeds"].([]any)); n != 2 { // Shogun Showdown + "coming soon"
		t.Fatalf("embeds: %d", n)
	}
	// State survives a restart.
	f2, _ := NewFreeGames(s, FreeGamesConfig{ChannelID: "c1", Country: "DE", Interval: time.Hour}, f.path[:strings.LastIndex(f.path, "/")])
	f2.epicURL, f2.gamerPowerURL = epic.URL, gp.URL
	f2.check(context.Background())
	if len(posts) != 1 {
		t.Fatal("restart must not repost")
	}
}

// ---------------------------------------------------------------------------
// Regression tests for the Graphify review of PR #1
// ---------------------------------------------------------------------------

// fakeDiscord points discordgo's REST endpoints at a test server.
func fakeDiscord(t *testing.T, h http.HandlerFunc) *discordgo.Session {
	t.Helper()
	srv := httptest.NewServer(h)
	oldC, oldW, oldU := discordgo.EndpointChannels, discordgo.EndpointWebhooks, discordgo.EndpointUsers
	discordgo.EndpointChannels = srv.URL + "/channels/"
	discordgo.EndpointWebhooks = srv.URL + "/webhooks/"
	discordgo.EndpointUsers = srv.URL + "/users/"
	t.Cleanup(func() {
		srv.Close()
		discordgo.EndpointChannels, discordgo.EndpointWebhooks, discordgo.EndpointUsers = oldC, oldW, oldU
	})
	s, _ := discordgo.New("Bot x")
	s.ShouldRetryOnRateLimit = false
	return s
}

func TestEditKeepsAttachmentAndStickerLinks(t *testing.T) {
	var edited []string
	s := fakeDiscord(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if c, ok := body["content"].(string); ok {
			edited = append(edited, c)
		}
		w.Write([]byte(`{"id":"200"}`))
	})
	st, _ := OpenStore(filepath.Join(t.TempDir(), "m.json"))
	st.Put(Record{SourceID: "100", SourceChannel: "ru", TargetChannel: "int", TargetIDs: []string{"200"}, WebhookID: "wh",
		ContentHash: contentHash("старый текст"), Links: []string{"https://cdn.example/big.mp4", "https://media.discordapp.net/stickers/1.png?size=160"}})
	b := &Bridge{s: s, store: st, tr: NewFallback(&fakeTr{name: "t", out: "new caption"}), ctx: context.Background(),
		routes: map[string]Route{"ru": {Target: "int", Lang: LangEN, Local: LangRU}},
		hooks:  map[string]*discordgo.Webhook{"int": {ID: "wh", Token: "tok"}}}
	b.edit(&discordgo.Message{ID: "100", ChannelID: "ru", Content: "новая подпись", Author: &discordgo.User{ID: "u"}})
	if len(edited) != 1 || !strings.Contains(edited[0], "new caption") || !strings.Contains(edited[0], "big.mp4") || !strings.Contains(edited[0], "stickers/1.png") {
		t.Fatalf("edited content lost links: %q", edited)
	}
}

func TestWebhookLookupDoesNotBlockOtherChannels(t *testing.T) {
	release := make(chan struct{})
	s := fakeDiscord(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/channels/slow/") {
			<-release // a hung Discord call for one channel
		}
		w.Write([]byte(`[{"id":"w1","name":"Bridge-Translator","token":"t"}]`))
	})
	defer close(release)
	b := &Bridge{s: s, hooks: map[string]*discordgo.Webhook{}}
	go b.webhook("slow")
	time.Sleep(100 * time.Millisecond) // let it take the cache path and start the slow call
	done := make(chan error, 1)
	go func() { _, err := b.webhook("fast"); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook lookup for one channel blocked another channel")
	}
}

func TestFreeGamesPartialBatchIsNotReposted(t *testing.T) {
	posts := 0
	s := fakeDiscord(t, func(w http.ResponseWriter, r *http.Request) {
		posts++
		if posts == 2 { // second batch of the first check fails
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"message":"boom","code":0}`))
			return
		}
		w.Write([]byte(`{"id":"1"}`))
	})
	ops, _ = OpenOps(filepath.Join(t.TempDir(), "ops.json"))
	defer func() { ops = nil }()
	f, _ := NewFreeGames(s, FreeGamesConfig{ChannelID: "c", Interval: time.Hour}, t.TempDir())
	var games []FreeGame
	for i := 0; i < 12; i++ {
		games = append(games, FreeGame{Key: fmt.Sprintf("k%d", i), Store: storeSteam, Title: fmt.Sprintf("G%d", i)})
	}
	sent, err := f.post(f.unposted(games), nil)
	if err == nil || len(sent) != 10 {
		t.Fatalf("expected 10 delivered and an error, got %d %v", len(sent), err)
	}
	f.markPosted(sent, time.Now())
	if left := f.unposted(games); len(left) != 2 {
		t.Fatalf("only the 2 undelivered games should remain, got %d", len(left))
	}
}

func TestCleanGiveawayTitleKeepsRealWords(t *testing.T) {
	for in, want := range map[string]string{
		"Feel Free":                       "Feel Free",
		"Free":                            "Free",
		"Feel Free (Steam) Giveaway":      "Feel Free",
		"Giveaway":                        "Giveaway",
		"Breathedge (Steam) Key Giveaway": "Breathedge",
	} {
		if got := cleanGiveawayTitle(in); got != want {
			t.Errorf("cleanGiveawayTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFreeGamesSaveFailureIsReportedAndRetried(t *testing.T) {
	ops, _ = OpenOps(filepath.Join(t.TempDir(), "ops.json"))
	defer func() { ops = nil }()
	f, _ := NewFreeGames(nil, FreeGamesConfig{ChannelID: "c", Interval: time.Hour}, t.TempDir())
	f.path = filepath.Join(t.TempDir(), "missing-dir", "freegames.json") // unwritable
	f.markPosted([]FreeGame{{Key: "k1"}}, time.Now())
	f.save()
	if !f.dirty {
		t.Fatal("a failed save must stay pending for a retry")
	}
	errs := 0
	for _, e := range ops.EventsBetween(time.Now().Add(-time.Minute), time.Now().Add(time.Minute)) {
		if e.Kind == EvError && strings.Contains(e.Text, "объявленных игр") {
			errs++
		}
	}
	if errs != 1 {
		t.Fatalf("save failure must be journaled, got %d errors", errs)
	}
	f.path = filepath.Join(t.TempDir(), "freegames.json")
	f.save()
	if f.dirty {
		t.Fatal("retry should succeed")
	}
}

func TestDeepLWithoutDetectedLanguageFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"translations":[{"detected_source_language":"","text":"Привет"}]}`))
	}))
	defer srv.Close()
	d := NewDeepL("k:fx")
	d.endpoint = srv.URL
	if _, err := d.Translate(context.Background(), "Hello", "", LangRU); err == nil {
		t.Fatal("missing detected language must be an error so the chain can fall back")
	}
}

func TestEmptyLLMTranslationNeverPostsJSON(t *testing.T) {
	m := mask("gg")
	res, err := finishLLM(parseLLM(`{"lang":"en","langs":["en"],"trivial":true,"translation":""}`), m)
	if err != nil || res.Text != "gg" || !res.Trivial {
		t.Fatalf("trivial empty translation: %+v %v", res, err)
	}
	if _, err := finishLLM(parseLLM(`{"lang":"de","langs":["de"],"trivial":false,"translation":""}`), mask("Hallo Leute")); err == nil {
		t.Fatal("non-trivial empty translation must be an error")
	}
	if res := parseLLM(`{"lang":"en","translation":""}`); strings.Contains(res.Text, "{") {
		t.Fatalf("raw JSON leaked into the text: %q", res.Text)
	}
}

type labeledTr struct {
	fakeTr
	label string
}

func (l *labeledTr) Label() string { return l.label }

func TestCooldownIsPerModel(t *testing.T) {
	a := &labeledTr{fakeTr{name: "gemini", err: errRateLimited}, "gemini(a)"}
	b := &labeledTr{fakeTr{name: "gemini", out: "ok"}, "gemini(b)"}
	f := NewFallback(a, b, &fakeTr{name: "last", out: "last"})
	f.Translate(context.Background(), "x", "", LangEN) // puts model a on cooldown
	out, err := f.Translate(context.Background(), "x", "", LangEN)
	if err != nil || out.Text != "ok" || b.hits != 2 {
		t.Fatalf("model b must not inherit model a's cooldown: %+v %v hits=%d", out, err, b.hits)
	}
}

func TestUserTypedPlaceholderSurvives(t *testing.T) {
	for _, in := range []string{`see <x i="0"/> here`, `see <x i="0"/> and https://example.com`} {
		m := mask(in)
		if got := m.restore(m.render(false), false); got != in {
			t.Errorf("restore(%q) = %q", in, got)
		}
	}
}

func TestOpsFlushFailureKeepsDataPending(t *testing.T) {
	o, _ := OpenOps(filepath.Join(t.TempDir(), "missing", "ops.json"))
	o.Add("azure", "chars", 5)
	if err := o.Flush(); err == nil {
		t.Fatal("expected a write error")
	}
	if !o.dirty {
		t.Fatal("unsaved data must stay marked dirty")
	}
	o.path = filepath.Join(t.TempDir(), "ops.json")
	if err := o.Flush(); err != nil || o.dirty {
		t.Fatalf("retry: %v dirty=%v", err, o.dirty)
	}
}

func TestReportNotMarkedSentWhenNothingDelivered(t *testing.T) {
	s := fakeDiscord(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden) // DMs closed
		w.Write([]byte(`{"message":"Cannot send messages to this user","code":50007}`))
	})
	n := NewNotifier(s, "user1", "") // DM only
	if err := n.SendFile("c", "r.txt", "x"); err == nil {
		t.Fatal("a report that reached nobody must not count as sent")
	}
}

func TestFixHomoglyphs(t *testing.T) {
	for in, want := range map[string]string{
		"hellо world":                 "hello world", // Cyrillic о
		"xyйня какая-то":              "хуйня какая-то",
		"Привeт":                      "Привет", // Latin e
		"обычный текст and English":   "обычный текст and English",
		"Fiшка":                       "Fiшка", // no clean conversion: untouched
		"Wi-Fi роутер":                "Wi-Fi роутер",
		"сo":                          "сo", // tie: untouched
		"см <@123> https://xо.com/пр": "см <@123> https://xо.com/пр",
		"iPhone 15 Pro":               "iPhone 15 Pro",
		"hell\u200bо":                 "hell\u200bo", // zero-width space inside the word
		"xy\u00adйня":                 "ху\u00adйня", // soft hyphen
	} {
		if got := fixHomoglyphs(in); got != want {
			t.Errorf("fixHomoglyphs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFetchEpicFallsBackToGlobalFeed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("country") != "" { // country feed broken: empty list
			w.Write([]byte(`{"data":{"Catalog":{"searchStore":{"elements":[]}}}}`))
			return
		}
		now := time.Now().UTC()
		fmt.Fprintf(w, `{"data":{"Catalog":{"searchStore":{"elements":[{"id":"g1","title":"Graveyard Keeper",
			"price":{"totalPrice":{"discountPrice":0,"originalPrice":1999}},
			"promotions":{"promotionalOffers":[{"promotionalOffers":[{"startDate":%q,"endDate":%q,"discountSetting":{"discountPercentage":0}}]}]}}]}}}}`,
			now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	}))
	defer srv.Close()
	ops, _ = OpenOps(filepath.Join(t.TempDir(), "ops.json"))
	defer func() { ops = nil }()
	f, _ := NewFreeGames(nil, FreeGamesConfig{ChannelID: "c", Country: "DE", Interval: time.Hour}, t.TempDir())
	f.epicURL = srv.URL
	cur, _, err := f.fetchEpic(context.Background(), time.Now())
	if err != nil || len(cur) != 1 || cur[0].Title != "Graveyard Keeper" || cur[0].Key[:8] != "epic:g1:" {
		t.Fatalf("global fallback: %+v %v", cur, err)
	}
}

func TestEpicRegionLockListedInAnnouncement(t *testing.T) {
	now := time.Now().UTC()
	game := fmt.Sprintf(`{"id":"g1","title":"Graveyard Keeper","price":{"totalPrice":{"discountPrice":0,"originalPrice":1999}},
		"promotions":{"promotionalOffers":[{"promotionalOffers":[{"startDate":%q,"endDate":%q,"discountSetting":{"discountPercentage":0}}]}]}}`,
		now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("country") {
		case "DE":
			w.Write([]byte(`{"data":{"Catalog":{"searchStore":{"elements":[]}}}}`))
		case "XX":
			w.WriteHeader(http.StatusInternalServerError) // unknown: not listed
		default:
			fmt.Fprintf(w, `{"data":{"Catalog":{"searchStore":{"elements":[%s]}}}}`, game)
		}
	}))
	defer srv.Close()
	ops, _ = OpenOps(filepath.Join(t.TempDir(), "ops.json"))
	defer func() { ops = nil }()
	f, _ := NewFreeGames(nil, FreeGamesConfig{ChannelID: "c", Country: "DE", Interval: time.Hour,
		CheckCountries: []string{"DE", "UA", "XX"}}, t.TempDir())
	f.epicURL = srv.URL
	cur, _, _ := f.fetchEpic(context.Background(), now)
	f.markUnavailable(context.Background(), cur, now)
	if len(cur) != 1 || len(cur[0].Unavailable) != 1 || cur[0].Unavailable[0] != "DE" {
		t.Fatalf("unavailable: %+v", cur)
	}
	e := gameEmbed(cur[0])
	last := e.Fields[len(e.Fields)-1]
	if !strings.Contains(last.Name, "Недоступно") || last.Value != "🇩🇪 Германия" {
		t.Fatalf("embed field: %+v", last)
	}
	if countryLabel("zz") != "🇿🇿 ZZ" {
		t.Fatal(countryLabel("zz"))
	}
}
