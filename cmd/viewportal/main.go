package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"log/slog"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/api"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/portal"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/session"
	"github.com/PrivateCaptcha/PrivateCaptcha/web"
	"github.com/PrivateCaptcha/PrivateCaptcha/widget"
)

const (
	listTemplateStart = `<html>
<body>
<strong>Portal Pages:</strong>
<ul>
`
	listTemplateEnd = `</ul>
</body>
</html>`
	gatePagePath = "/" + common.GateEndpoint + "/" + common.PageEndpoint
)

var (
	srv          *portal.Server
	pages        []portal.ViewPortalPage
	assetVersion string
)

func previewQuery(r *http.Request) url.Values {
	query := r.URL.Query()
	ref := r.Referer()
	if ref == "" {
		return query
	}
	page, err := url.Parse(ref)
	if err != nil {
		return query
	}
	for key, values := range page.Query() {
		if query.Get(key) == "" {
			query[key] = values
		}
	}
	return query
}

func alertFromQuery(query url.Values) portal.AlertRenderContext {
	return portal.AlertRenderContext{
		InfoMessage:    query.Get("info"),
		WarningMessage: query.Get("warn"),
		SuccessMessage: query.Get("success"),
		ErrorMessage:   query.Get("error"),
	}
}

func enterpriseFromQuery(query url.Values) bool {
	v := query.Get("enterprise")
	if v == "" {
		return true
	}
	return v != "false" && v != "0"
}

func listPages(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set(common.HeaderContentType, common.ContentTypeHTML)
	_, _ = w.Write([]byte(listTemplateStart))
	for _, p := range pages {
		if !p.ShowInList {
			continue
		}
		_, _ = fmt.Fprintf(w, "<li><a href=\"%s\">%s</a></li>\n", strings.TrimSuffix(p.Path, "{$}"), p.Path)
	}
	_, _ = fmt.Fprintf(w, "<li><a href=\"%s\">API Gate Page</a></li>\n", gatePagePath)
	_, _ = w.Write([]byte(listTemplateEnd))
}

type previewFeatureFlags struct {
	ctx   context.Context
	flags common.FeatureFlags
}

func (f previewFeatureFlags) Enabled(feature, _ string) bool {
	return f.flags.Enabled(f.ctx, feature, nil, nil)
}

func serveGatePage(w http.ResponseWriter, r *http.Request) {
	out := &bytes.Buffer{}
	if err := api.GatePageTemplate.Execute(out, struct{ Sitekey, ScriptURL, PuzzleURL, StartMode, Domain, CompletePath string }{
		db.TestPropertySitekey, "/widget/js/privatecaptcha.js", "/" + common.PuzzleEndpoint, "click", "example.com", api.GateCompletePath,
	}); err != nil {
		slog.ErrorContext(r.Context(), "Failed to render gate page", common.ErrAttr(err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set(common.HeaderContentType, common.ContentTypeHTML)
	_, _ = out.WriteTo(w)
}

func stubGateCompleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.PostFormValue(common.ParamPrivateCaptchaSolution) == "" {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func servePage(p portal.ViewPortalPage) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		query := previewQuery(r)
		alert := alertFromQuery(query)
		model := p.ModelFunc(alert)

		reqCtx := &portal.RequestContext{
			Features: previewFeatureFlags{
				ctx:   ctx,
				flags: srv.FeatureFlags,
			},
			Path:        r.URL.Path,
			CurrentYear: time.Now().Year(),
			UserName:    "Jane Doe",
			UserEmail:   "jane@example.com",
			LoggedIn:    true,
			API:         "//api.privatecaptcha.local",
		}

		if (r.Method == http.MethodGet) && (len(srv.Tips) > 0) {
			pattern := strings.TrimPrefix(p.Path, srv.Prefix)
			tip := srv.Tips[randv2.IntN(len(srv.Tips))]
			if slices.Contains(tip.Patterns, pattern) {
				reqCtx.Tip = tip
			}
		}

		platformCtx := &portal.PlatformRenderContext{
			GitCommit:  assetVersion,
			Enterprise: enterpriseFromQuery(query),
			//Argon2IDMemoryBudget: config.NewStaticValue(common.Argon2IDMemoryBudgetKey, "256"),
		}

		out, err := srv.RenderResponse(ctx, p.Template, model, reqCtx, platformCtx)
		if err != nil {
			log.Printf("Failed to render %s: %v", p.Template, err)
			http.Error(w, fmt.Sprintf("Render error: %v", err), http.StatusInternalServerError)
			return
		}

		slog.InfoContext(ctx, "Handling request", "path", p.Path, "method", r.Method)

		w.Header().Set(common.HeaderContentType, common.ContentTypeHTML)
		_, _ = out.WriteTo(w)
	}
}

func registerLogoutRoute(router *http.ServeMux, server *portal.Server) {
	router.HandleFunc("POST "+server.RelURL(common.LogoutEndpoint), func(w http.ResponseWriter, r *http.Request) {
		common.Redirect(server.RelURL(common.LoginEndpoint), http.StatusOK, w, r)
	})
}

func previewWithoutData(r *http.Request) bool {
	return previewQuery(r).Get("data") == "no"
}

func withStatsDelay(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(randv2.N(time.Second))
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
			handler(w, r)
		}
	}
}

func stubPropertyStatsPeriod(period string) (points, shift int) {
	switch period {
	case portal.PeriodEndpointWeek:
		return 7, 2
	case portal.PeriodEndpointMonth:
		return 30, 4
	case portal.PeriodEndpointYear:
		return 12, 6
	default:
		return 24, 0
	}
}

func stubPropertyStatsHandler(w http.ResponseWriter, r *http.Request) {
	if previewWithoutData(r) {
		common.SendJSONResponse(r.Context(), w, &portal.PropertyStatsResponse{
			Requested: []*portal.PropertyStatsPoint{},
			Verified:  []*portal.PropertyStatsPoint{},
			Failed:    []*portal.PropertyStatsPoint{},
		})
		return
	}
	now := time.Now().UTC()
	period := r.PathValue(common.ParamPeriod)
	points, shift := stubPropertyStatsPeriod(period)
	timestamp := func(i int) time.Time { return now.Add(-time.Duration(i) * time.Hour) }
	switch period {
	case portal.PeriodEndpointWeek, portal.PeriodEndpointMonth:
		timestamp = func(i int) time.Time { return now.AddDate(0, 0, -i) }
	case portal.PeriodEndpointYear:
		now = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		timestamp = func(i int) time.Time { return now.AddDate(0, -i, 0) }
	}
	requested := make([]*portal.PropertyStatsPoint, 0, points)
	verified := make([]*portal.PropertyStatsPoint, 0, points)
	failed := make([]*portal.PropertyStatsPoint, 0, points)
	// Shuffle the counts so the chart varies while its total still matches the user-agent breakdown.
	for i, sample := range randv2.Perm(points) {
		date := timestamp(points - 1 - i).Unix()
		count := (sample + 1) * 5 * (1 + shift)
		verifyPercent := 70 + randv2.IntN(21)
		requested = append(requested, &portal.PropertyStatsPoint{
			Date:  date,
			Value: count,
		})
		verified = append(verified, &portal.PropertyStatsPoint{
			Date:  date,
			Value: count * verifyPercent / 100,
		})
		failed = append(failed, &portal.PropertyStatsPoint{
			Date:  date,
			Value: count * randv2.IntN(11) / 100,
		})
	}

	common.SendJSONResponse(r.Context(), w, &portal.PropertyStatsResponse{
		Requested: requested,
		Verified:  verified,
		Failed:    failed,
	})
}

func stubPropertyUserAgentStatsHandler(w http.ResponseWriter, r *http.Request) {
	if previewWithoutData(r) {
		common.SendJSONResponse(r.Context(), w, &portal.PropertyUserAgentStatsResponse{
			Browsers: []common.UserAgentCount{},
			OSes:     []common.UserAgentCount{},
			Devices:  []common.UserAgentCount{},
		})
		return
	}
	points, shift := stubPropertyStatsPeriod(r.PathValue(common.ParamPeriod))
	total := uint64(points * (points + 1) / 2 * 5 * (1 + shift))
	offset := uint64(shift)
	breakdown := func(names []string, shares []uint64) []common.UserAgentCount {
		entries := make([]common.UserAgentCount, 0, len(names))
		remaining := total
		for i, name := range names {
			count := total * shares[i] / 100
			if i == len(names)-1 {
				count = remaining
			}
			entries = append(entries, common.UserAgentCount{
				Name:  name,
				Count: count,
			})
			remaining -= count
		}
		return entries
	}
	common.SendJSONResponse(r.Context(), w, &portal.PropertyUserAgentStatsResponse{
		Browsers:      breakdown([]string{"Chrome", "Safari", "Firefox", "Edge", "Opera", "Other"}, []uint64{45 - offset, 20 + offset, 12, 10, 5, 8}),
		OSes:          breakdown([]string{"Windows", "iOS", "Android", "macOS", "Linux", "Other"}, []uint64{34 + offset, 29 - offset, 18, 11, 6, 2}),
		Devices:       breakdown([]string{"Desktop", "Mobile", "Tablet", "Unknown"}, []uint64{53 - offset, 38 + offset, 7, 2}),
		UniqueClients: 32 + 15*offset,
	})
}

func stubPropertyRequesterStatsHandler(w http.ResponseWriter, r *http.Request) {
	stats := portal.PropertyRequesterStatsResponse{Requesters: []common.RequesterStat{}}
	if !previewWithoutData(r) {
		period := r.PathValue(common.ParamPeriod)
		_, shift := stubPropertyStatsPeriod(period)
		stats.UniqueNetworks = 126 + 200*uint64(shift)
		stats.UniqueClients = 30 + 15*uint64(shift)
		days := uint64(1)
		switch period {
		case portal.PeriodEndpointWeek:
			days = 7
		case portal.PeriodEndpointMonth:
			days = 30
		case portal.PeriodEndpointYear:
			days = 365
		}
		counts := func(issued, verified uint64) common.RequesterStat {
			return common.RequesterStat{
				Issued:       issued * days,
				Verified:     verified * days,
				RequestShare: float64(issued) / 1000,
			}
		}
		client := func(browser string, major uint16, os string, issued, verified uint64) common.RequesterStat {
			row := counts(issued, verified)
			row.Browser = browser
			row.BrowserMajor = major
			row.OS = os
			return row
		}
		network := func(prefix string, issued, verified uint64) common.RequesterStat {
			row := counts(issued, verified)
			row.Network = prefix
			return row
		}
		stats.Requesters = []common.RequesterStat{
			client("Firefox", 145, "Linux", 320, 210),
			client("Chrome", 143, "Windows", 245, 198),
			client("Safari", 26, "iOS", 180, 160),
			client("Chrome", 142, "Android", 95, 78),
			client("Edge", 143, "Windows", 65, 50),
			network("2001:db8::/32", 125, 96),
			network("192.0.0.0/16", 115, 98),
			network("198.51.0.0/16", 90, 72),
			network("203.0.0.0/16", 70, 50),
			network("2001:db9::/32", 45, 28),
		}
	}
	common.SendJSONResponse(r.Context(), w, stats)
}

func stubOrgStatsHandler(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	points := 24
	timestamp := func(i int) time.Time { return now.Add(-time.Duration(i) * time.Hour) }
	switch r.PathValue(common.ParamPeriod) {
	case portal.PeriodEndpointWeek:
		points = 28
		timestamp = func(i int) time.Time { return now.Add(-time.Duration(i) * 6 * time.Hour) }
	case portal.PeriodEndpointMonth:
		points = 30
		timestamp = func(i int) time.Time { return now.AddDate(0, 0, -i) }
	case portal.PeriodEndpointYear:
		points = 12
		timestamp = func(i int) time.Time { return now.AddDate(0, -i, 0) }
	}

	seriesNames := []string{"Main Site", "Checkout", "Documentation", "Blog", "Support", "Others"}
	series := make([]*portal.OrgStatsSeries, 0, len(seriesNames))
	for index, name := range seriesNames {
		series = append(series, &portal.OrgStatsSeries{Name: name, Index: index})
	}

	data := make([]*portal.OrgStatsPoint, 0, points*len(series))
	for i := points - 1; i >= 0; i-- {
		for index := range series {
			data = append(data, &portal.OrgStatsPoint{
				Date: timestamp(i).Unix(), Value: (points - i) * (index + 1), Series: index,
			})
		}
	}

	common.SendJSONResponse(r.Context(), w, &portal.OrgStatsResponse{Series: series, Data: data})
}

func stubFormStatsHandler(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	success := make([]*portal.FormStatsPoint, 0, 24)
	for i := 23; i >= 0; i-- {
		t := now.Add(-time.Duration(i) * time.Hour)
		success = append(success, &portal.FormStatsPoint{
			Date:  t.Unix(),
			Value: (24 - i) * 4,
		})
	}

	failure := make([]*portal.FormStatsPoint, 0, len(success))
	for _, pt := range success {
		failure = append(failure, &portal.FormStatsPoint{
			Date:  pt.Date,
			Value: pt.Value / 4,
		})
	}

	common.SendJSONResponse(r.Context(), w, &portal.FormStatsResponse{
		Success: success,
		Failure: failure,
	})
}

func stubRuleStatsHandler(w http.ResponseWriter, r *http.Request) {
	if previewWithoutData(r) {
		common.SendJSONResponse(r.Context(), w, &portal.PropertyRuleStatsResponse{
			Usage:  []*portal.PropertyRuleStatsPoint{},
			Series: []*portal.AccountStatsSeries{},
			Data:   []*portal.AccountStatsPoint{},
		})
		return
	}
	now := time.Now().UTC().Truncate(24 * time.Hour)
	names := []string{"Outdated browsers", "Known bots", "Country filter", "Custom header", "Missing user agent", "Other"}
	series := make([]*portal.AccountStatsSeries, 0, len(names))
	for index, name := range names {
		series = append(series, &portal.AccountStatsSeries{Name: name, Index: index})
	}
	period := r.PathValue(common.ParamPeriod)
	buckets, _ := stubPropertyStatsPeriod(period)
	if period == portal.PeriodEndpointToday {
		buckets = 1
		now = now.AddDate(0, 0, -1)
	}
	data := make([]*portal.AccountStatsPoint, 0, buckets*len(series))
	for i := buckets - 1; i >= 0; i-- {
		date := now.AddDate(0, 0, -i)
		if period == portal.PeriodEndpointYear {
			date = time.Date(now.Year(), now.Month()-time.Month(i), 1, 0, 0, 0, 0, time.UTC)
		}
		for index := range series {
			data = append(data, &portal.AccountStatsPoint{
				Date:   date.Unix(),
				Value:  (buckets - i) * (len(series) - index),
				Series: index,
			})
		}
	}
	common.SendJSONResponse(r.Context(), w, &portal.PropertyRuleStatsResponse{
		Series: series,
		Data:   data,
	})
}

func stubPuzzleHandler(salt *puzzle.Salt) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		level := int(common.DifficultyLevelMedium)
		if levelStr := r.PathValue("level"); len(levelStr) > 0 {
			if value, err := strconv.Atoi(levelStr); err == nil && (value > 0) && (value < int(common.MaxDifficultyLevel)) {
				level = value
			}
		}

		p := puzzle.NewComputePuzzle(0, [16]byte{}, uint8(level))
		if err := p.Init(puzzle.DefaultValidityPeriod); err != nil {
			slog.ErrorContext(ctx, "Failed to create puzzle", common.ErrAttr(err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		payload, err := p.Serialize(ctx, salt, nil)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to serialize puzzle", common.ErrAttr(err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set(common.HeaderContentType, common.ContentTypePlain)
		payload.Write(w)
	}
}

func stubAccountStatsHandler(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	data := make([]*portal.AccountStatsPoint, 0, 12)
	for i := 11; i >= 0; i-- {
		t := now.AddDate(0, -i, 0)
		data = append(data, &portal.AccountStatsPoint{
			Date:   t.Unix(),
			Value:  (12 - i) * 100,
			Series: 0,
		})
	}

	common.SendJSONResponse(r.Context(), w, &portal.AccountStatsResponse{
		Series: []*portal.AccountStatsSeries{&portal.AccountStatsSeries{Name: "Acme Corp", Index: 0}},
		Data:   data,
	})
}

func main() {
	ctx := context.Background()
	assetVersion = web.AssetVersion()

	dataCtx, err := web.LoadData()
	if err != nil {
		log.Fatalf("Failed to load data: %v", err)
	}

	tips, err := web.LoadTips()
	if err != nil {
		log.Fatalf("Failed to load tips: %v", err)
	}

	srv = &portal.Server{
		Prefix:   "/portal",
		APIURL:   "http://localhost:8080/api",
		Stage:    common.StageDev,
		Sessions: &session.Manager{Store: &session.StubSessionStore{}},
		DataCtx:  dataCtx,
		XSRF:     &common.XSRFMiddleware{Key: "viewportal-key", Timeout: 1 * time.Hour},
		Tips:     tips,
	}

	builder := portal.NewTemplatesBuilder()
	if err := builder.AddFS(ctx, web.Templates(), "core"); err != nil {
		log.Fatalf("Failed to add template FS: %v", err)
	}

	if err := srv.Init(ctx, builder, assetVersion, 1*time.Hour, &sync.WaitGroup{}); err != nil {
		log.Fatalf("Failed to init portal server: %v", err)
	}

	pages = srv.BuildViewPortalPages()

	sort.Slice(pages, func(i, j int) bool {
		return pages[i].Path < pages[j].Path
	})

	router := http.NewServeMux()
	router.Handle("/portal/", http.StripPrefix("/portal/", web.StaticDev()))
	router.Handle("GET /widget/", http.StripPrefix("/widget/", widget.Static("")))

	puzzleSalt := puzzle.NewSalt([]byte("viewportal-salt"))
	puzzleHandler := stubPuzzleHandler(puzzleSalt)
	router.HandleFunc("/"+common.PuzzleEndpoint, puzzleHandler)
	router.HandleFunc("/"+common.PuzzleEndpoint+"/{level}", puzzleHandler)
	router.HandleFunc("/portal/"+common.EchoPuzzleEndpoint+"/{level}", puzzleHandler)
	router.HandleFunc("GET "+gatePagePath, serveGatePage)
	router.HandleFunc("POST "+api.GateCompletePath, stubGateCompleteHandler)

	for _, p := range pages {
		router.HandleFunc(p.Path, servePage(p))
	}
	registerLogoutRoute(router, srv)

	// mock JSON endpoints for organization, property, rule, and account stats
	orgStatsPattern := fmt.Sprintf("/portal/%s/{%s}/%s/{%s}",
		common.OrgEndpoint, common.ParamOrg,
		common.StatsEndpoint, common.ParamPeriod)
	router.HandleFunc(orgStatsPattern, withStatsDelay(stubOrgStatsHandler))

	statsPattern := fmt.Sprintf("/portal/%s/{%s}/%s/{%s}/%s/{%s}",
		common.OrgEndpoint, common.ParamOrg,
		common.PropertyEndpoint, common.ParamProperty,
		common.StatsEndpoint, common.ParamPeriod)
	router.HandleFunc(statsPattern, withStatsDelay(stubPropertyStatsHandler))
	userAgentStatsPattern := fmt.Sprintf("/portal/%s/{%s}/%s/{%s}/%s/{%s}",
		common.OrgEndpoint, common.ParamOrg,
		common.PropertyEndpoint, common.ParamProperty,
		common.UserAgentStatsEndpoint, common.ParamPeriod)
	router.HandleFunc(userAgentStatsPattern, withStatsDelay(stubPropertyUserAgentStatsHandler))
	requesterStatsPattern := fmt.Sprintf("/portal/%s/{%s}/%s/{%s}/%s/{%s}",
		common.OrgEndpoint, common.ParamOrg,
		common.PropertyEndpoint, common.ParamProperty,
		common.RequesterStatsEndpoint, common.ParamPeriod)
	router.HandleFunc(requesterStatsPattern, withStatsDelay(stubPropertyRequesterStatsHandler))

	formStatsPattern := fmt.Sprintf("/portal/%s/{%s}/%s/{%s}/%s/{%s}",
		common.OrgEndpoint, common.ParamOrg,
		common.FormEndpoint, common.ParamForm,
		common.StatsEndpoint, common.ParamPeriod)
	router.HandleFunc(formStatsPattern, withStatsDelay(stubFormStatsHandler))

	ruleStatsPattern := fmt.Sprintf("/portal/%s/{%s}/%s/{%s}/%s/{%s}",
		common.OrgEndpoint, common.ParamOrg,
		common.PropertyEndpoint, common.ParamProperty,
		common.RuleStatsEndpoint, common.ParamPeriod)
	router.HandleFunc(ruleStatsPattern, withStatsDelay(stubRuleStatsHandler))

	accountStatsPattern := fmt.Sprintf("/portal/%s/%s",
		common.UserEndpoint, common.StatsEndpoint)
	router.HandleFunc(accountStatsPattern, withStatsDelay(stubAccountStatsHandler))

	// root URL and /portal/ both redirect to default org (same as real portal)
	defaultOrgPath := srv.PartsURL(common.OrgEndpoint, "org1")
	portalRoot := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, defaultOrgPath, http.StatusFound)
	}
	router.HandleFunc("/{$}", portalRoot)

	// page list available at /list
	router.HandleFunc("/list", listPages)

	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	port := listener.Addr().(*net.TCPAddr).Port
	log.Printf("Listening at http://localhost:%d/", port)
	log.Printf("Page list at http://localhost:%d/list", port)
	log.Fatal(http.Serve(listener, router))
}
