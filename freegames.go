package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Free-games announcer: checks the Epic Games Store and Steam giveaways a few
// times a day and posts every new free-to-keep game once to a Discord channel,
// pinging @everyone.
//
// Sources:
//   - Epic: the store's own free-games endpoint (current and upcoming giveaways)
//   - Steam: GamerPower's giveaways API (free-to-keep Steam games). Its terms
//     require a link back to GamerPower.com, which every Steam post includes.

// FreeGame is one giveaway, normalized across sources.
type FreeGame struct {
	Key         string // unique per giveaway (source + id + window)
	Store       string // "Epic Games Store" / "Steam"
	Title       string
	Description string
	URL         string
	Image       string
	WorthText   string // original price, e.g. "€19.99"; "" if unknown
	Start, End  time.Time
	Source      string   // attribution line for the embed
	EpicID      string   // Epic catalog element id
	Unavailable []string // country codes where the giveaway isn't offered
}

type FreeGamesConfig struct {
	ChannelID string
	Country   string // Epic store country (prices)
	Interval  time.Duration
	// Countries checked for Epic region locks; the announcement lists those
	// where the game can't be claimed.
	CheckCountries []string
}

type FreeGames struct {
	s    *discordgo.Session
	cfg  FreeGamesConfig
	http *http.Client
	path string

	epicURL, gamerPowerURL string

	mu     sync.Mutex
	posted map[string]time.Time // giveaway key -> giveaway end (or post time if unknown)
	dirty  bool                 // posted changed and isn't on disk yet
}

func NewFreeGames(s *discordgo.Session, cfg FreeGamesConfig, dataDir string) (*FreeGames, error) {
	f := &FreeGames{
		s: s, cfg: cfg,
		http:          &http.Client{Timeout: 20 * time.Second},
		path:          dataDir + "/freegames.json",
		epicURL:       "https://store-site-backend-static-ipv4.ak.epicgames.com/freeGamesPromotions",
		gamerPowerURL: "https://www.gamerpower.com/api/giveaways?platform=steam&type=game",
		posted:        map[string]time.Time{},
	}
	raw, err := os.ReadFile(f.path)
	if err == nil {
		if err := json.Unmarshal(raw, &f.posted); err != nil {
			return nil, fmt.Errorf("freegames state: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return f, nil
}

// Run checks shortly after start and then every Interval.
func (f *FreeGames) Run(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second): // let the gateway connect first
	}
	f.check(ctx)
	t := time.NewTicker(f.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.check(ctx)
		}
	}
}

func (f *FreeGames) check(ctx context.Context) {
	now := time.Now()
	var current, upcoming []FreeGame

	epicNow, epicNext, err := f.fetchEpic(ctx, now)
	if err != nil {
		recordError("бесплатные игры, Epic: %v", err)
	}
	current = append(current, epicNow...)
	upcoming = epicNext

	steam, err := f.fetchSteam(ctx, now)
	if err != nil {
		recordError("бесплатные игры, Steam (GamerPower): %v", err)
	}
	current = append(current, steam...)

	fresh := f.unposted(current)
	if len(fresh) == 0 {
		return
	}
	f.markUnavailable(ctx, fresh, now)
	sent, err := f.post(fresh, upcoming)
	if err != nil {
		recordError("публикация бесплатных игр в канал %s: %v", f.cfg.ChannelID, err)
	}
	// Remember what was delivered even if a later batch failed, so it isn't reposted.
	if len(sent) > 0 {
		f.markPosted(sent, now)
		ops.Add("freegames", "posted", int64(len(sent)))
	}
	f.save()
}

// markUnavailable fills Unavailable for new Epic games: a country's feed that
// loads fine but lacks the game's active free offer means the giveaway is
// region-locked there. Countries whose feed fails to load are not listed.
func (f *FreeGames) markUnavailable(ctx context.Context, games []FreeGame, now time.Time) {
	hasEpic := false
	for _, g := range games {
		hasEpic = hasEpic || (g.Store == storeEpic && g.EpicID != "")
	}
	if !hasEpic {
		return
	}
	for _, cc := range f.cfg.CheckCountries {
		q := url.Values{"locale": {"en-US"}, "country": {cc}, "allowCountries": {cc}}
		var resp epicResponse
		if err := f.getJSON(ctx, f.epicURL+"?"+q.Encode(), &resp); err != nil {
			log.Printf("free games: Epic feed for %s: %v", cc, err)
			continue
		}
		offered := map[string]bool{}
		cur, _ := parseEpic(resp, now)
		for _, g := range cur {
			offered[g.EpicID] = true
		}
		for i := range games {
			if games[i].Store == storeEpic && games[i].EpicID != "" && !offered[games[i].EpicID] {
				games[i].Unavailable = append(games[i].Unavailable, cc)
			}
		}
	}
}

// countryLabel renders "🇩🇪 Германия" for a two-letter code.
func countryLabel(cc string) string {
	cc = strings.ToUpper(cc)
	flag := ""
	if len(cc) == 2 && cc[0] >= 'A' && cc[0] <= 'Z' && cc[1] >= 'A' && cc[1] <= 'Z' {
		flag = string([]rune{rune(cc[0]) - 'A' + 0x1F1E6, rune(cc[1]) - 'A' + 0x1F1E6}) + " "
	}
	if name, ok := countryNames[cc]; ok {
		return flag + name
	}
	return flag + cc
}

var countryNames = map[string]string{
	"DE": "Германия", "AT": "Австрия", "CH": "Швейцария", "NL": "Нидерланды", "BE": "Бельгия",
	"PL": "Польша", "UA": "Украина", "CZ": "Чехия", "FR": "Франция", "ES": "Испания", "IT": "Италия",
	"GB": "Великобритания", "US": "США", "CA": "Канада", "TR": "Турция", "KZ": "Казахстан",
	"LT": "Литва", "LV": "Латвия", "EE": "Эстония", "GE": "Грузия", "MD": "Молдова", "RO": "Румыния",
	"SE": "Швеция", "NO": "Норвегия", "FI": "Финляндия", "DK": "Дания", "PT": "Португалия", "IE": "Ирландия",
}

func (f *FreeGames) unposted(games []FreeGame) []FreeGame {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []FreeGame
	seen := map[string]bool{}
	for _, g := range games {
		if _, done := f.posted[g.Key]; !done && !seen[g.Key] {
			out = append(out, g)
			seen[g.Key] = true
		}
	}
	return out
}

func (f *FreeGames) markPosted(games []FreeGame, now time.Time) {
	f.mu.Lock()
	for _, g := range games {
		until := g.End
		if until.IsZero() {
			until = now.Add(30 * 24 * time.Hour) // unknown end: remember for a month
		}
		f.posted[g.Key] = until
	}
	// Forget giveaways that ended over a week ago.
	for k, until := range f.posted {
		if now.Sub(until) > 7*24*time.Hour {
			delete(f.posted, k)
		}
	}
	f.dirty = true
	f.mu.Unlock()
}

// save writes the posted-giveaway list. On failure it is reported and retried
// on the next check; the in-memory list still prevents reposts until a restart.
func (f *FreeGames) save() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirty {
		return
	}
	if err := writeFileAtomic(f.path, f.posted); err != nil {
		recordError("не удалось сохранить список объявленных игр (%s): %v — после перезапуска раздачи могут повториться", f.path, err)
		return
	}
	f.dirty = false
}

func writeFileAtomic(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---------------------------------------------------------------------------
// Discord message
// ---------------------------------------------------------------------------

const maxEmbeds = 10 // Discord's limit per message

// post sends the games in batches of up to 10 embeds and returns the games
// whose batches were delivered.
func (f *FreeGames) post(games []FreeGame, upcoming []FreeGame) (sent []FreeGame, err error) {
	sort.SliceStable(games, func(i, j int) bool { return games[i].Store < games[j].Store })
	for len(games) > 0 {
		n := min(len(games), maxEmbeds)
		batch := games[:n]
		games = games[n:]

		embeds := make([]*discordgo.MessageEmbed, 0, maxEmbeds)
		for _, g := range batch {
			embeds = append(embeds, gameEmbed(g))
		}
		hasEpic := false
		for _, g := range batch {
			hasEpic = hasEpic || g.Store == storeEpic
		}
		if hasEpic && len(upcoming) > 0 && len(embeds) < maxEmbeds {
			embeds = append(embeds, upcomingEmbed(upcoming))
		}
		_, err := f.s.ChannelMessageSendComplex(f.cfg.ChannelID, &discordgo.MessageSend{
			Content: freeGamesHeadline(batch),
			Embeds:  embeds,
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Parse: []discordgo.AllowedMentionType{discordgo.AllowedMentionTypeEveryone},
			},
		})
		if err != nil {
			return sent, err
		}
		sent = append(sent, batch...)
	}
	return sent, nil
}

func freeGamesHeadline(games []FreeGame) string {
	if len(games) == 1 {
		return "@everyone 🎮 **Новая бесплатная игра! / New free game!**"
	}
	return fmt.Sprintf("@everyone 🎮 **Новые бесплатные игры (%d)! / New free games (%d)!**", len(games), len(games))
}

const (
	storeEpic  = "Epic Games Store"
	storeSteam = "Steam"
)

func gameEmbed(g FreeGame) *discordgo.MessageEmbed {
	color := 0x2A2A2A // Epic
	if g.Store == storeSteam {
		color = 0x1B2838
	}
	price := "**Бесплатно / Free**"
	if g.WorthText != "" {
		price = "~~" + g.WorthText + "~~ → **Бесплатно / Free**"
	}
	fields := []*discordgo.MessageEmbedField{
		{Name: "Магазин / Store", Value: g.Store, Inline: true},
		{Name: "Цена / Price", Value: price, Inline: true},
	}
	until := "Пока не закончится / While it lasts"
	if !g.End.IsZero() {
		until = fmt.Sprintf("<t:%d:f> (<t:%d:R>)", g.End.Unix(), g.End.Unix()) // shown in each reader's time zone
	}
	fields = append(fields, &discordgo.MessageEmbedField{Name: "Забрать до / Claim until", Value: until})
	if len(g.Unavailable) > 0 {
		names := make([]string, len(g.Unavailable))
		for i, cc := range g.Unavailable {
			names[i] = countryLabel(cc)
		}
		fields = append(fields, &discordgo.MessageEmbedField{
			Name: "⚠️ Недоступно в / Not available in", Value: strings.Join(names, ", ")})
	}
	desc := truncate(strings.TrimSpace(g.Description), 300)
	if g.Source != "" {
		desc = strings.TrimSpace(desc + "\n\n-# " + g.Source)
	}
	e := &discordgo.MessageEmbed{
		Title:       truncate(g.Title, 250),
		URL:         g.URL,
		Description: desc,
		Color:       color,
		Fields:      fields,
	}
	if g.Image != "" {
		e.Image = &discordgo.MessageEmbedImage{URL: g.Image}
	}
	return e
}

func upcomingEmbed(games []FreeGame) *discordgo.MessageEmbed {
	var b strings.Builder
	for i, g := range games {
		if i == 5 {
			break
		}
		if g.URL != "" {
			fmt.Fprintf(&b, "• [%s](%s)", escapeMarkdown(g.Title), g.URL)
		} else {
			fmt.Fprintf(&b, "• %s", escapeMarkdown(g.Title))
		}
		if !g.Start.IsZero() {
			fmt.Fprintf(&b, " — <t:%d:R>", g.Start.Unix())
		}
		b.WriteString("\n")
	}
	return &discordgo.MessageEmbed{
		Title:       "⏳ Скоро бесплатно в Epic / Coming soon on Epic",
		Description: b.String(),
		Color:       0x555555,
	}
}

// ---------------------------------------------------------------------------
// Epic Games Store
// ---------------------------------------------------------------------------

type epicResponse struct {
	Data struct {
		Catalog struct {
			SearchStore struct {
				Elements []epicElement `json:"elements"`
			} `json:"searchStore"`
		} `json:"Catalog"`
	} `json:"data"`
}

type epicElement struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	ProductSlug string `json:"productSlug"`
	URLSlug     string `json:"urlSlug"`
	KeyImages   []struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	} `json:"keyImages"`
	CatalogNs struct {
		Mappings []epicMapping `json:"mappings"`
	} `json:"catalogNs"`
	OfferMappings []epicMapping `json:"offerMappings"`
	Price         struct {
		TotalPrice struct {
			OriginalPrice int `json:"originalPrice"`
			DiscountPrice int `json:"discountPrice"`
			FmtPrice      struct {
				OriginalPrice string `json:"originalPrice"`
			} `json:"fmtPrice"`
		} `json:"totalPrice"`
	} `json:"price"`
	Promotions *struct {
		PromotionalOffers         []epicOfferGroup `json:"promotionalOffers"`
		UpcomingPromotionalOffers []epicOfferGroup `json:"upcomingPromotionalOffers"`
	} `json:"promotions"`
}

type epicMapping struct {
	PageSlug string `json:"pageSlug"`
	PageType string `json:"pageType"`
}

type epicOfferGroup struct {
	PromotionalOffers []struct {
		StartDate       time.Time `json:"startDate"`
		EndDate         time.Time `json:"endDate"`
		DiscountSetting struct {
			DiscountPercentage int `json:"discountPercentage"`
		} `json:"discountSetting"`
	} `json:"promotionalOffers"`
}

func (f *FreeGames) fetchEpic(ctx context.Context, now time.Time) (current, upcoming []FreeGame, err error) {
	q := url.Values{"locale": {"en-US"}, "country": {f.cfg.Country}, "allowCountries": {f.cfg.Country}}
	var resp epicResponse
	if err := f.getJSON(ctx, f.epicURL+"?"+q.Encode(), &resp); err != nil {
		return nil, nil, err
	}
	// The country-filtered feed sometimes comes back empty for days (seen for DE
	// during the 2026 holiday giveaways) while the global one is fine. The game
	// IDs are the same, so falling back can't cause reposts.
	if len(resp.Data.Catalog.SearchStore.Elements) == 0 {
		var global epicResponse
		if err := f.getJSON(ctx, f.epicURL+"?locale=en-US", &global); err == nil &&
			len(global.Data.Catalog.SearchStore.Elements) > 0 {
			log.Printf("free games: Epic feed for %s is empty, using the global feed", f.cfg.Country)
			ops.Add("freegames", "epic_global_fallback", 1)
			resp = global
		}
	}
	current, upcoming = parseEpic(resp, now)
	return current, upcoming, nil
}

// parseEpic picks games that are free right now (an active promotion that makes
// the price 0) and games that will be free soon. In Epic's data a free
// giveaway has discountPercentage 0, i.e. "pay 0% of the price".
func parseEpic(resp epicResponse, now time.Time) (current, upcoming []FreeGame) {
	for _, el := range resp.Data.Catalog.SearchStore.Elements {
		if el.Promotions == nil || strings.Contains(strings.ToLower(el.Title), "mystery game") {
			continue
		}
		g := FreeGame{
			Store:       storeEpic,
			Title:       el.Title,
			Description: el.Description,
			URL:         epicLink(el),
			Image:       epicImage(el),
			EpicID:      el.ID,
		}
		if el.Price.TotalPrice.OriginalPrice > 0 {
			g.WorthText = el.Price.TotalPrice.FmtPrice.OriginalPrice
		}
		for _, grp := range el.Promotions.PromotionalOffers {
			for _, o := range grp.PromotionalOffers {
				free := o.DiscountSetting.DiscountPercentage == 0 || el.Price.TotalPrice.DiscountPrice == 0
				if free && !now.Before(o.StartDate) && now.Before(o.EndDate) {
					c := g
					c.Start, c.End = o.StartDate, o.EndDate
					c.Key = "epic:" + el.ID + ":" + o.StartDate.UTC().Format(time.RFC3339)
					current = append(current, c)
				}
			}
		}
		for _, grp := range el.Promotions.UpcomingPromotionalOffers {
			for _, o := range grp.PromotionalOffers {
				if o.DiscountSetting.DiscountPercentage == 0 && o.StartDate.After(now) {
					c := g
					c.Start, c.End = o.StartDate, o.EndDate
					upcoming = append(upcoming, c)
				}
			}
		}
	}
	sort.Slice(upcoming, func(i, j int) bool { return upcoming[i].Start.Before(upcoming[j].Start) })
	return current, upcoming
}

func epicLink(el epicElement) string {
	slug := ""
	for _, m := range append(el.CatalogNs.Mappings, el.OfferMappings...) {
		if m.PageSlug != "" && (m.PageType == "productHome" || slug == "") {
			slug = m.PageSlug
			if m.PageType == "productHome" {
				break
			}
		}
	}
	if slug == "" {
		slug = strings.TrimSuffix(el.ProductSlug, "/home")
	}
	if slug == "" || slug == "[]" {
		return "https://store.epicgames.com/free-games"
	}
	return "https://store.epicgames.com/p/" + slug
}

func epicImage(el epicElement) string {
	prefer := []string{"OfferImageWide", "DieselStoreFrontWide", "featuredMedia", "Thumbnail", "OfferImageTall"}
	for _, t := range prefer {
		for _, img := range el.KeyImages {
			if img.Type == t && strings.HasPrefix(img.URL, "http") {
				return img.URL
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Steam (via GamerPower)
// ---------------------------------------------------------------------------

type gamerPowerGiveaway struct {
	ID           int    `json:"id"`
	Title        string `json:"title"`
	Worth        string `json:"worth"`
	Image        string `json:"image"`
	Description  string `json:"description"`
	OpenURL      string `json:"open_giveaway_url"`
	PageURL      string `json:"gamerpower_url"`
	Type         string `json:"type"`
	Platforms    string `json:"platforms"`
	EndDate      string `json:"end_date"`
	Status       string `json:"status"`
	Instructions string `json:"instructions"`
}

var (
	platformTagRe    = regexp.MustCompile(`(?i)\s*\((steam|pc|steam key)\)`)
	giveawaySuffixRe = regexp.MustCompile(`(?i)\s+(key\s+)?giveaway\s*$`) // GamerPower's own suffix only
	keyGiveawayRe    = regexp.MustCompile(`(?i)\bkey\s+giveaway\b|\(steam key\)`)
	keyInstrRe       = regexp.MustCompile(`(?i)\b(keys?|redeem|activation code)\b`)
)

// cleanGiveawayTitle turns "Breathedge (Steam) Key Giveaway" into "Breathedge".
func cleanGiveawayTitle(t string) string {
	clean := platformTagRe.ReplaceAllString(t, "")
	clean = strings.TrimSpace(giveawaySuffixRe.ReplaceAllString(clean, ""))
	if clean == "" { // never leave a game without a name
		return strings.TrimSpace(t)
	}
	return clean
}

func (f *FreeGames) fetchSteam(ctx context.Context, now time.Time) ([]FreeGame, error) {
	var list []gamerPowerGiveaway
	if err := f.getJSON(ctx, f.gamerPowerURL, &list); err != nil {
		return nil, err
	}
	return parseGamerPower(list, now), nil
}

func parseGamerPower(list []gamerPowerGiveaway, now time.Time) []FreeGame {
	var out []FreeGame
	for _, g := range list {
		if !strings.EqualFold(g.Status, "active") || !strings.EqualFold(g.Type, "game") ||
			!strings.Contains(strings.ToLower(g.Platforms), "steam") {
			continue
		}
		// Partner key giveaways (sign up on a third-party site, limited keys) are
		// skipped: only games that are simply free to claim on Steam are announced.
		if keyGiveawayRe.MatchString(g.Title) || keyInstrRe.MatchString(g.Instructions) {
			continue
		}
		end := parseGamerPowerDate(g.EndDate)
		if !end.IsZero() && end.Before(now) {
			continue
		}
		link := g.OpenURL
		if link == "" {
			link = g.PageURL
		}
		worth := g.Worth
		if strings.EqualFold(worth, "N/A") || worth == "$0.00" {
			worth = ""
		}
		desc := g.Description
		out = append(out, FreeGame{
			Key:         "gp:" + strconv.Itoa(g.ID),
			Store:       storeSteam,
			Title:       cleanGiveawayTitle(g.Title),
			Description: desc,
			URL:         link,
			Image:       g.Image,
			WorthText:   worth,
			End:         end,
			Source:      "Данные о раздаче / Giveaway data: [GamerPower.com](https://www.gamerpower.com)",
		})
	}
	return out
}

// GamerPower dates look like "2026-12-25 23:59:00" (or "N/A").
func parseGamerPowerDate(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05", strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t
}

// ---------------------------------------------------------------------------

func (f *FreeGames) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Treasure_Bot/1.0 (+https://github.com/treasure-0/go-discord-bridge-translator)")
	req.Header.Set("Accept", "application/json")
	resp, err := f.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusCreated && strings.Contains(u, "gamerpower"):
		return nil // GamerPower: 201 = no active giveaways
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.Unmarshal(data, v)
}
