// Package myshows provides a client for the MyShows JSON-RPC API
// and helpers to sync TV-show episode data into the local DB.
package myshows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"movies-api/db/models"
	"movies-api/db/store"
	"movies-api/internal/imagecache"
	"movies-api/movies/tmdb"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sync/singleflight"
	"golang.org/x/text/unicode/norm"
)

var httpClient = &http.Client{Timeout: 10 * time.Second}

// OnEpisodesUpdated is called after SyncEpisodes successfully upserts episode data
// for a show, with the affected card_id — lets the caller (wired in cmd/main.go)
// invalidate any per-profile watched/unwatched cache entries for that show instead
// of waiting for them to go stale on their own.
var OnEpisodesUpdated func(cardID string)

// ─── JSON-RPC client ──────────────────────────────────────────────────────────

func rpc(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	apiURL, _ := store.GetSetting(ctx, "myshows_api_url")
	if apiURL == "" {
		apiURL = store.SettingDefaults["myshows_api_url"]
	}

	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
		"id":      1,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("myshows rpc %s: status %d", method, resp.StatusCode)
	}

	raw, _ := io.ReadAll(resp.Body)
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if envelope.Error != nil {
		return nil, fmt.Errorf("myshows rpc %s: %s", method, envelope.Error.Message)
	}
	return envelope.Result, nil
}

// ─── Title normalization ──────────────────────────────────────────────────────

var multiSpace = regexp.MustCompile(`\s+`)

func normalizeTitle(s string) string {
	s = norm.NFD.String(s)
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue // combining diacritics
		}
		b.WriteRune(r)
	}
	s = b.String()
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "-", " ")
	s = strings.ReplaceAll(s, "_", " ")

	var out strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' {
			out.WriteRune(r)
		}
	}
	return strings.TrimSpace(multiSpace.ReplaceAllString(out.String(), " "))
}

// ─── FindShow ─────────────────────────────────────────────────────────────────

// FindShow searches MyShows for a TV show and returns its myshows_id.
// mc must have OriginalTitle set; titleEN is the English title (may be empty).
// Returns 0 if not found.
func FindShow(ctx context.Context, mc *store.MediaCardEpInfo, titleEN string) int {
	if mc.OriginalTitle == "" {
		return 0
	}

	orig := normalizeTitle(mc.OriginalTitle)
	year := mc.Year // "2020" from first_air_date

	// Helper: normalise titleOriginal, falling back to title (like Python: titleOriginal or title).
	normShowTitle := func(titleOriginal, title string) string {
		if titleOriginal != "" {
			return normalizeTitle(titleOriginal)
		}
		return normalizeTitle(title)
	}

	// 1. Search by IMDB ID
	if mc.ImdbID != nil && *mc.ImdbID != "" {
		imdbNum := strings.TrimLeft(*mc.ImdbID, "t")
		id, _ := strconv.Atoi(imdbNum)
		if id > 0 {
			res, err := rpc(ctx, "shows.GetByExternalId", map[string]any{
				"id": id, "source": "imdb",
			})
			if err == nil {
				var show struct {
					ID            int    `json:"id"`
					TitleOriginal string `json:"titleOriginal"`
					Title         string `json:"title"`
				}
				if json.Unmarshal(res, &show) == nil && show.ID > 0 {
					found := normShowTitle(show.TitleOriginal, show.Title)
					origEN := normalizeTitle(titleEN)
					titleNorm := normalizeTitle(mc.Title)
					if found == orig || strings.Contains(found, orig) || strings.Contains(orig, found) ||
						(titleNorm != "" && (found == titleNorm || strings.Contains(found, titleNorm) || strings.Contains(titleNorm, found))) ||
						(origEN != "" && (found == origEN || strings.Contains(found, origEN) || strings.Contains(origEN, found))) {
						log.Printf("myshows: %s → show_id=%d (imdb)", mc.CardID, show.ID)
						return show.ID
					}
					log.Printf("myshows: %s imdb match rejected %q != %q / %q", mc.CardID, found, orig, origEN)
				}
			}
		}
	}

	// Helper: search GetCatalog by title+year
	type msShow struct {
		ID            int    `json:"id"`
		TitleOriginal string `json:"titleOriginal"`
		Title         string `json:"title"`
		Year          int    `json:"year"`
	}

	searchCatalog := func(query, yr string) []msShow {
		params := map[string]any{"search": map[string]any{"query": query}}
		if yr != "" {
			if y, err := strconv.Atoi(yr); err == nil {
				params["search"].(map[string]any)["year"] = y
			}
		}
		res, err := rpc(ctx, "shows.GetCatalog", params)
		if err != nil || res == nil {
			return nil
		}
		var raw []json.RawMessage
		json.Unmarshal(res, &raw) //nolint:errcheck
		var shows []msShow
		for _, item := range raw {
			var wrapped struct {
				Show msShow `json:"show"`
			}
			if json.Unmarshal(item, &wrapped) == nil && wrapped.Show.ID > 0 {
				shows = append(shows, wrapped.Show)
				continue
			}
			var s msShow
			if json.Unmarshal(item, &s) == nil && s.ID > 0 {
				shows = append(shows, s)
			}
		}
		return shows
	}

	// findIn checks normalized title match against both titleOriginal and title, with optional year.
	findIn := func(shows []msShow, norm string, yr string) int {
		matches := func(s msShow) bool {
			t := normShowTitle(s.TitleOriginal, s.Title)
			tRu := normalizeTitle(s.Title)
			return t == norm || tRu == norm
		}
		// Pass 1: exact match with year
		for _, s := range shows {
			if matches(s) && (yr == "" || strconv.Itoa(s.Year) == yr) {
				return s.ID
			}
		}
		// Pass 2: exact match within ±1 year (year may differ by 1 between TMDB and MyShows)
		if yr != "" {
			if y, err := strconv.Atoi(yr); err == nil {
				for _, s := range shows {
					if matches(s) && s.Year > 0 && (s.Year-y >= -1 && s.Year-y <= 1) {
						return s.ID
					}
				}
			}
		}
		return 0
	}

	logTop := func(shows []msShow) {
		n := 3
		if len(shows) < n {
			n = len(shows)
		}
		parts := make([]string, n)
		for i, s := range shows[:n] {
			parts[i] = fmt.Sprintf("%q(%d)", normShowTitle(s.TitleOriginal, s.Title), s.Year)
		}
		log.Printf("myshows: catalog top-%d: %v", n, parts)
	}

	// 2. Search by original title + year
	shows := searchCatalog(mc.OriginalTitle, year)
	if sid := findIn(shows, orig, year); sid > 0 {
		log.Printf("myshows: %s → show_id=%d (catalog orig)", mc.CardID, sid)
		return sid
	}

	// 2b. Also search by Russian title if different from original
	titleNorm := normalizeTitle(mc.Title)
	if mc.Title != "" && mc.Title != mc.OriginalTitle {
		ruShows := searchCatalog(mc.Title, year)
		if sid := findIn(ruShows, titleNorm, year); sid > 0 {
			log.Printf("myshows: %s → show_id=%d (catalog ru)", mc.CardID, sid)
			return sid
		}
	}

	// 3. Search by English title
	if titleEN != "" {
		origEN := normalizeTitle(titleEN)
		enShows := searchCatalog(titleEN, year)
		if sid := findIn(enShows, origEN, year); sid > 0 {
			log.Printf("myshows: %s → show_id=%d (catalog en)", mc.CardID, sid)
			return sid
		}
		// Year ±1 (TMDB and MyShows sometimes differ)
		if year != "" {
			if y, err := strconv.Atoi(year); err == nil {
				for _, adj := range []string{strconv.Itoa(y - 1), strconv.Itoa(y + 1)} {
					adjShows := searchCatalog(titleEN, adj)
					if sid := findIn(adjShows, origEN, adj); sid > 0 {
						log.Printf("myshows: %s → show_id=%d (catalog en, year±1=%s)", mc.CardID, sid, adj)
						return sid
					}
				}
			}
		}
		// Short title before ":"
		if idx := strings.Index(titleEN, ":"); idx > 0 {
			short := strings.TrimSpace(titleEN[:idx])
			shortNorm := normalizeTitle(short)
			sShows := searchCatalog(short, year)
			if sid := findIn(sShows, shortNorm, year); sid > 0 {
				log.Printf("myshows: %s → show_id=%d (catalog en short)", mc.CardID, sid)
				return sid
			}
		}
	}

	logTop(shows)
	log.Printf("myshows: %s not found (orig=%q ru=%q en=%q year=%s)", mc.CardID, mc.OriginalTitle, mc.Title, titleEN, year)
	return 0
}

// ─── ShouldSync ───────────────────────────────────────────────────────────────

// ShouldSync returns true if the episode list needs refreshing.
func ShouldSync(mc *store.MediaCardEpInfo) bool {
	return store.EpisodeSyncDue(mc, time.Now())
}

// ─── SyncEpisodes ─────────────────────────────────────────────────────────────

// nextSpecialEpisodeNumber handles a MyShows API quirk: multiple specials
// within the same season all report episodeNumber=0. The episodes table's
// primary key is (tmdb_show_id, season, episode) (see db/store/episodes.go),
// so leaving every special in a season at 0 makes them collide on upsert —
// only the last one processed in a batch survives, and UpsertEpisodes' own
// stale-row cleanup then deletes the rest as "renumbered" duplicates (lost
// data, not just a cosmetic renumbering — see the vps incident this fixes,
// dev/instance-sync.md). Assigns each a unique negative number instead
// (-1, -2, …), scoped to one sync call via seq (season → count so far).
//
// Both places that parse MyShows' episode list — SyncEpisodes below (the
// background per-show sync) and getWatchedEpisodesForShow in user_sync.go
// (the per-user "Импорт с MyShows" flow) — must call this the same way; it
// used to be duplicated ad hoc in SyncEpisodes only, which is exactly how
// user_sync.go's copy ended up missing it.
func nextSpecialEpisodeNumber[T ~int | ~int16](seq map[T]T, season T) T {
	seq[season]++
	return -seq[season]
}

var episodeSyncGroup singleflight.Group

// SyncEpisodes coalesces concurrent refreshes of the same show.
func SyncEpisodes(ctx context.Context, mc *store.MediaCardEpInfo) error {
	return runEpisodeSync(ctx, mc, true)
}

// RefreshEpisodes checks freshness again inside the per-show lock: a queued
// card may have already been refreshed by another request or background worker.
func RefreshEpisodes(ctx context.Context, mc *store.MediaCardEpInfo) error {
	return runEpisodeSync(ctx, mc, false)
}

func runEpisodeSync(ctx context.Context, mc *store.MediaCardEpInfo, force bool) error {
	result := episodeSyncGroup.DoChan(strconv.FormatInt(mc.TmdbID, 10), func() (any, error) {
		if !force {
			fresh := store.GetMediaCardEpInfo(ctx, mc.CardID)
			if fresh == nil {
				return nil, fmt.Errorf("episode card unavailable")
			}
			if !ShouldSync(fresh) {
				return nil, nil
			}
			mc = fresh
		}
		return nil, syncEpisodes(ctx, mc)
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-result:
		return r.Err
	}
}

func syncEpisodes(ctx context.Context, mc *store.MediaCardEpInfo) error {
	if mc.MyshowsID == nil {
		return fmt.Errorf("no myshows_id for %s", mc.CardID)
	}

	res, err := rpc(ctx, "shows.GetById", map[string]any{
		"showId":       *mc.MyshowsID,
		"withEpisodes": true,
	})
	if err != nil {
		return err
	}

	var show struct {
		Episodes []struct {
			ID            int    `json:"id"`
			SeasonNumber  *int   `json:"seasonNumber"`
			EpisodeNumber *int   `json:"episodeNumber"`
			Title         string `json:"title"`
			Runtime       *int   `json:"runtime"`
			IsSpecial     bool   `json:"isSpecial"`
			AirDate       string `json:"airDate"`
			AirDateUTC    string `json:"airDateUTC"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(res, &show); err != nil {
		return err
	}
	if len(show.Episodes) == 0 {
		return fmt.Errorf("no episodes returned for show_id=%d", *mc.MyshowsID)
	}

	seenID := map[int]bool{}        // deduplicate by MyShows episode ID
	seenKey := map[[2]int16]bool{}  // guard against PK conflicts
	specialSeq := map[int16]int16{} // season → next counter for ep-0 specials
	var rows []store.EpisodeRow

	for _, ep := range show.Episodes {
		if ep.SeasonNumber == nil || ep.ID == 0 {
			continue
		}
		if seenID[ep.ID] {
			continue
		}
		seenID[ep.ID] = true

		// Regular episodes must have an episode number and air date.
		// Specials (isSpecial:true) are kept even without an episode number or air date.
		if !ep.IsSpecial {
			if ep.EpisodeNumber == nil {
				continue
			}
			if ep.AirDate == "" && ep.AirDateUTC == "" {
				continue
			}
		}

		snum := int16(*ep.SeasonNumber)
		var enum int16
		if ep.EpisodeNumber != nil {
			enum = int16(*ep.EpisodeNumber)
		}

		if ep.IsSpecial && enum == 0 {
			enum = nextSpecialEpisodeNumber(specialSeq, snum)
		}

		key := [2]int16{snum, enum}
		if seenKey[key] {
			continue
		}
		seenKey[key] = true

		var airDate *time.Time
		for _, s := range []string{ep.AirDateUTC, ep.AirDate} {
			if len(s) >= 10 {
				if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
					airDate = &t
					break
				}
			}
		}

		var durSec *int
		if ep.Runtime != nil && *ep.Runtime > 0 {
			d := *ep.Runtime * 60
			durSec = &d
		}

		title := ep.Title
		var titlePtr *string
		if title != "" {
			titlePtr = &title
		}

		isSpecial := ep.IsSpecial || enum <= 0 || snum == 0
		h := EpisodeHash(int(snum), int(enum), mc.OriginalTitle)

		rows = append(rows, store.EpisodeRow{
			MyshowsEpID: ep.ID,
			Season:      snum,
			Episode:     enum,
			Title:       titlePtr,
			DurationSec: durSec,
			IsSpecial:   isSpecial,
			Hash:        h,
			AirDate:     airDate,
		})
	}

	if len(rows) == 0 {
		return fmt.Errorf("no valid episodes after filtering")
	}

	if err := store.UpsertEpisodes(ctx, mc.TmdbID, rows); err != nil {
		return fmt.Errorf("upsert episodes: %w", err)
	}

	if OnEpisodesUpdated != nil {
		OnEpisodesUpdated(mc.CardID)
	}

	log.Printf("myshows: synced %d episodes for %s", len(rows), mc.CardID)
	return nil
}

// SyncEpisodesByID синхронизирует эпизоды по tmdb_id + myshows_id.
// force=false пропускает шоу у которых эпизоды уже есть (холодный долив);
// force=true перетягивает заново (фоновое обновление календаря).
// Берёт OriginalTitle из карточки если она есть.
func SyncEpisodesByID(ctx context.Context, tmdbID int64, myshowsID int, force bool) error {
	if !force && store.HasEpisodes(ctx, tmdbID) {
		return nil
	}
	cardID := fmt.Sprintf("%d_tv", tmdbID)
	mc := store.GetMediaCardEpInfo(ctx, cardID)
	if mc == nil {
		// Карточки нет — создаём из TMDB. Иначе /myshows/watching отдаёт пустой
		// title (LEFT JOIN media_cards), и в календаре сериал без названия.
		if ent := tmdb.GetVideoDetails(false, tmdbID); ent != nil {
			store.UpsertMediaCard(ent, &models.TorrentDetails{})
			imagecache.WarmCard(ent.PosterPath, ent.BackdropPath)
			mc = store.GetMediaCardEpInfo(ctx, cardID)
		}
	}
	if mc == nil {
		// TMDB не нашёл — продолжаем заглушкой, эпизоды всё равно запишем.
		mc = &store.MediaCardEpInfo{
			CardID:        cardID,
			TmdbID:        tmdbID,
			OriginalTitle: "",
		}
	}
	mc.MyshowsID = &myshowsID
	return SyncEpisodes(ctx, mc)
}

// ─── Episode runtime ───────────────────────────────────────────────────────────

// FetchEpisodeRuntime returns the median runtime (minutes) of regular episodes
// from MyShows for the show, or 0 if unavailable. Requires mc.MyshowsID to be set.
// Used as a fallback for episode_run_time when TMDB has no value.
func FetchEpisodeRuntime(ctx context.Context, mc *store.MediaCardEpInfo) int {
	if mc.MyshowsID == nil {
		return 0
	}
	res, err := rpc(ctx, "shows.GetById", map[string]any{
		"showId":       *mc.MyshowsID,
		"withEpisodes": true,
	})
	if err != nil {
		return 0
	}
	var show struct {
		Episodes []struct {
			SeasonNumber  *int `json:"seasonNumber"`
			EpisodeNumber *int `json:"episodeNumber"`
			Runtime       *int `json:"runtime"`
			IsSpecial     bool `json:"isSpecial"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(res, &show); err != nil {
		return 0
	}
	var runtimes []int
	for _, ep := range show.Episodes {
		if ep.IsSpecial || ep.Runtime == nil || *ep.Runtime <= 0 {
			continue
		}
		if ep.SeasonNumber == nil || *ep.SeasonNumber <= 0 {
			continue
		}
		if ep.EpisodeNumber == nil || *ep.EpisodeNumber <= 0 {
			continue
		}
		runtimes = append(runtimes, *ep.Runtime)
	}
	if len(runtimes) == 0 {
		return 0
	}
	sort.Ints(runtimes)
	n := len(runtimes)
	if n%2 == 0 {
		return (runtimes[n/2-1] + runtimes[n/2]) / 2
	}
	return runtimes[n/2]
}

// ─── Movie runtime ─────────────────────────────────────────────────────────────

// FetchMovieRuntime searches MyShows (movies.GetCatalog) by original title +
// year and returns the runtime in minutes for a confident match, or 0.
// Mirrors the matching logic in plugins/myshows.js
// (getMovieIdByOriginalTitle/getBestMovieCandidate): exact normalized-title
// match within ±1 year, disambiguated by exact release date when there are
// several candidates. releaseDate is the card's release_date ("2020-01-15",
// ISO — may be empty).
func FetchMovieRuntime(ctx context.Context, originalTitle string, year int, releaseDate string) int {
	if originalTitle == "" {
		return 0
	}
	res, err := rpc(ctx, "movies.GetCatalog", map[string]any{
		"search": map[string]any{"query": originalTitle, "year": year},
	})
	if err != nil {
		return 0
	}
	var items []struct {
		Movie struct {
			TitleOriginal string `json:"titleOriginal"`
			Year          int    `json:"year"`
			ReleaseDate   string `json:"releaseDate"` // "dd.mm.yyyy"
			Runtime       int    `json:"runtime"`
		} `json:"movie"`
	}
	if err := json.Unmarshal(res, &items); err != nil {
		return 0
	}

	target := normalizeTitle(originalTitle)
	var candidates []int
	for i, it := range items {
		if it.Movie.TitleOriginal == "" || normalizeTitle(it.Movie.TitleOriginal) != target {
			continue
		}
		if year > 0 && it.Movie.Year > 0 && absInt(it.Movie.Year-year) > 1 {
			continue
		}
		candidates = append(candidates, i)
	}
	switch len(candidates) {
	case 0:
		return 0
	case 1:
		return items[candidates[0]].Movie.Runtime
	}
	for _, i := range candidates {
		if releaseDatesMatch(items[i].Movie.ReleaseDate, releaseDate) {
			return items[i].Movie.Runtime
		}
	}
	return 0
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// releaseDatesMatch compares MyShows' "dd.mm.yyyy" against our "yyyy-mm-dd".
func releaseDatesMatch(myshowsDate, isoDate string) bool {
	if myshowsDate == "" || isoDate == "" {
		return false
	}
	parts := strings.Split(myshowsDate, ".")
	if len(parts) != 3 {
		return false
	}
	return parts[2]+"-"+parts[1]+"-"+parts[0] == isoDate
}

// ─── Hash helpers ─────────────────────────────────────────────────────────────

// EpisodeHash mirrors Lampa.Utils.hash(buildEpisodeHashString(s, e, origTitle)).
func EpisodeHash(season, episode int, origTitle string) string {
	var s string
	if season > 10 {
		s = fmt.Sprintf("%d:%d%s", season, episode, origTitle)
	} else {
		s = fmt.Sprintf("%d%d%s", season, episode, origTitle)
	}
	return mediaHash(s)
}

func mediaHash(s string) string {
	var h uint32
	for _, c := range s {
		h = h*31 + uint32(c)
	}
	signed := int32(h)
	if signed < 0 {
		signed = -signed
	}
	return strconv.Itoa(int(signed))
}
