// SPDX-License-Identifier: AGPL-3.0-only

// Package octelemetry is the OpenCode command-line front end.
//
// It owns flag parsing, the build call, the report writer handoff, the summary
// text and the optional local server. All schema math lives in
// internal/report/opencode and all source reading in
// internal/source/opencode, so this package never touches a metric.
package octelemetry

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/jadmadi/agentmeter/v2/internal/datewindow"
	"github.com/jadmadi/agentmeter/v2/internal/emit"
	"github.com/jadmadi/agentmeter/v2/internal/pyjson"
	ocreport "github.com/jadmadi/agentmeter/v2/internal/report/opencode"
	ocsource "github.com/jadmadi/agentmeter/v2/internal/source/opencode"
	"github.com/jadmadi/agentmeter/v2/internal/terminal"
	ocweb "github.com/jadmadi/agentmeter/v2/opencode-telemetry/web"
)

// DefaultOutDir is CWD-relative because a binary cannot assume a source tree.
const DefaultOutDir = "./data/oc"

// GlobalName is the JS bundle global the renderer reads.
const GlobalName = "OPENCODE_TELEMETRY"

// usage is printed for --help and for a malformed invocation.
const usage = `OpenCode telemetry: build a speed, token and cost report from the
OpenCode v2 SQLite store (session_v2 / session_message).

Usage:
  agentmeter oc [flags]

Flags:
`

// Run executes the OpenCode telemetry command and returns its process exit
// code: 0 on success, 1 on a build or write failure, 2 on a flag error.
func Run(args []string) int {
	return run(args, os.Stdout, os.Stderr)
}

// run is Run with injectable streams so the CLI is testable.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("oc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage)
		fs.PrintDefaults()
	}

	dbPath := fs.String("db", ocsource.DefaultDBPath(), "OpenCode database")
	models := fs.String("models", "", "comma-separated model filters")
	since := fs.String("since", "", "earliest local date, YYYY-MM-DD")
	until := fs.String("until", "", "latest local date, YYYY-MM-DD")
	outDir := fs.String("out", DefaultOutDir, "output directory")
	noTitles := fs.Bool("no-titles", false, "omit session titles")
	fullPaths := fs.Bool("full-paths", false, "keep full project paths")
	baseline := fs.String("baseline", "", "pace-index baseline window, YYYY-MM-DD..YYYY-MM-DD")
	minSeconds := fs.Float64("min-seconds", 0.5, "minimum LLM seconds")
	maxSeconds := fs.Float64("max-seconds", 300.0, "maximum LLM seconds")
	minTokens := fs.Int64("min-tokens", 20, "minimum generated tokens")
	minRate := fs.Float64("min-rate", 3.0, "minimum generated tokens/s")
	maxRate := fs.Float64("max-rate", 400.0, "maximum generated tokens/s")
	serve := fs.Bool("serve", false, "build once, serve the report, and open it")
	watch := fs.Bool("watch", false, "watch the store, rebuild, and serve (implies --serve)")
	port := fs.Int("port", 8000, "port for --serve")
	noOpen := fs.Bool("no-open", false, "do not open a browser with --serve")
	jsonOut := fs.Bool("json", false, "print telemetry data to stdout (report files are still written)")

	var parseOut strings.Builder
	fs.SetOutput(&parseOut)
	parseErr := fs.Parse(args)
	fs.SetOutput(stderr)
	if parseErr != nil {
		if errors.Is(parseErr, flag.ErrHelp) {
			fmt.Fprint(stdout, parseOut.String())
			return 0
		}
		fmt.Fprint(stderr, parseOut.String())
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "agentmeter oc: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}
	if err := datewindow.Validate(*since, *until); err != nil {
		fmt.Fprintf(stderr, "agentmeter oc: %v\n", err)
		return 2
	}
	resolvedDB := ocsource.ExpandUser(*dbPath)
	if info, err := os.Stat(resolvedDB); err == nil && info.IsDir() {
		fmt.Fprintln(stderr, "agentmeter oc: --db is a directory; pass the opencode.db file inside it")
		return 1
	}
	if *watch {
		*serve = true
	}

	thresholds := ocreport.Thresholds{
		MinSeconds: *minSeconds,
		MaxSeconds: *maxSeconds,
		MinTokens:  *minTokens,
		MinRate:    *minRate,
		MaxRate:    *maxRate,
	}
	buildReport := func() (map[string]any, string, string, string, error) {
		data, err := ocreport.Build(ocreport.Options{
			DBPath:        resolvedDB,
			ModelFilters:  splitModels(*models),
			Since:         *since,
			Until:         *until,
			IncludeTitles: !*noTitles,
			FullPaths:     *fullPaths,
			Thresholds:    &thresholds,
			Baseline:      *baseline,
		})
		if err != nil {
			return nil, "", "", "", err
		}
		jsonPath, jsPath, htmlPath, err := emit.WriteReport(*outDir, data, ocweb.IndexHTML, GlobalName)
		return data, jsonPath, jsPath, htmlPath, err
	}

	data, jsonPath, jsPath, htmlPath, err := buildReport()
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if *jsonOut {
		raw, err := pyjson.JSONBytes(data)
		if err != nil {
			fmt.Fprintf(stderr, "agentmeter oc: encode JSON: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(raw))
	} else {
		printSummary(stdout, data, jsonPath, jsPath, htmlPath)
	}

	if *watch {
		err := emit.Watch(
			filepath.Dir(htmlPath),
			*port,
			!*noOpen,
			0,
			func() string { return ocsource.Fingerprint(resolvedDB) },
			func() error {
				_, _, _, _, err := buildReport()
				return err
			},
		)
		if err != nil {
			fmt.Fprintf(stderr, "agentmeter oc: watch: %v\n", err)
			return 1
		}
		return 0
	}
	if *serve {
		if err := emit.Serve(filepath.Dir(htmlPath), *port, !*noOpen); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		return 0
	}
	if !*jsonOut {
		fmt.Fprintf(stdout, "Open %s in a browser, or re-run with --serve.\n", htmlPath)
	}
	return 0
}

// splitModels parses the comma-separated --models filter.
func splitModels(list string) []string {
	parts := strings.Split(list, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// printSummary renders a compact, unit-explicit terminal summary.
func printSummary(w io.Writer, data map[string]any, jsonPath, jsPath, htmlPath string) {
	meta := object(data, "meta")
	totals := object(data, "totals")
	timed := object(data, "timed")
	cache := object(data, "cache")
	cost := object(data, "cost")
	timing := object(meta, "timing")

	count := func(value any) string { return terminal.Count(int64(numberOf(value))) }
	compact := func(value any) string { return terminal.Compact(numberOf(value)) }

	steps := numberOf(totals["steps"])
	timedN := numberOf(object(timed, "all")["n"])
	percent := 0.0
	if steps > 0 {
		percent = timedN / steps * 100
	}
	terminal.Title(w, "AgentMeter · OpenCode")
	fmt.Fprintln(w)
	terminal.Line(w, "SOURCE", fmt.Sprintf("%s assistant steps · %s sessions · %s models",
		count(meta["stepsScanned"]), count(meta["sessions"]), count(meta["models"])))
	rows := fmt.Sprintf("%s steps · %s timed (%.1f%%) · %s empty · %s fork copies",
		count(totals["steps"]), count(timedN), percent, count(timing["empty"]), count(meta["duplicatesSkipped"]))
	if collisions := int64(numberOf(meta["fingerprintCollisions"])); collisions > 0 {
		rows += fmt.Sprintf(" · %s collisions", terminal.Count(collisions))
	}
	terminal.Line(w, "ROWS", rows)

	reasoningShare, _ := floatOf(totals["reasoningShare"])
	terminal.Line(w, "TOKENS", fmt.Sprintf("%s generated · %s visible · %s reasoning (%.1f%%)",
		compact(totals["generatedTokens"]), compact(totals["outputTokens"]),
		compact(totals["reasoningTokens"]), reasoningShare*100))

	timedAll := object(timed, "all")
	if timedN > 0 {
		terminal.Line(w, "SPEED", fmt.Sprintf("%s / %s / %s tok/s (weighted / median / p90) · visible median %s tok/s",
			text(timedAll["weighted"]), text(timedAll["median"]), text(timedAll["p90"]), text(timedAll["visibleMedian"])))
	}
	timedText := object(timed, "text")
	if numberOf(timedText["n"]) > 0 {
		terminal.Line(w, "FINAL", fmt.Sprintf("%s / %s / %s tok/s (weighted / median / p90) · %s replies",
			text(timedText["weighted"]), text(timedText["median"]), text(timedText["p90"]),
			count(timedText["n"])))
	}
	runtimeSection := object(data, "runtime")
	if numberOf(runtimeSection["steps"]) > 0 {
		modelShare, _ := floatOf(runtimeSection["modelTimeShare"])
		toolShare, _ := floatOf(runtimeSection["weightedShare"])
		terminal.Line(w, "CLOCK", fmt.Sprintf("model %.0f%% · tools %.0f%% · tool p90 %ss",
			modelShare*100, toolShare*100, text(runtimeSection["p90ToolSeconds"])))
	}
	printClockByTool(w, runtimeSection)
	costParts := []string{fmt.Sprintf("$%s recorded (floor)", money(numberOf(cost["recorded"])))}
	if savings, ok := floatOf(cache["savings"]); ok {
		costParts = append(costParts, fmt.Sprintf("~$%s counterfactual cache savings", money(savings)))
	}
	if perStep := text(cost["perStep"]); perStep != "-" {
		costParts = append(costParts, "$"+perStep+"/step")
	}
	terminal.Line(w, "COST", strings.Join(costParts, " · "))
	terminal.Note(w, "recorded = provider-reported; free and subscription models report $0, so $/step is a floor")
	terminal.Note(w, "cache savings are a counterfactual at fitted prices, not billed savings")
	terminal.Note(w, "cache writes are not reported, not zero")
	if hitRate, ok := floatOf(cache["hitRate"]); ok {
		cacheLine := fmt.Sprintf("%.1f%% read", hitRate*100)
		if share, ok := floatOf(cache["writeShare"]); ok && share > 0 {
			cacheLine += fmt.Sprintf(" · %.2f%% write", share*100)
		} else {
			cacheLine += " · write not reported"
		}
		terminal.Line(w, "CACHE", cacheLine)
	}

	models := topModels(data, 14)
	if len(models) > 0 {
		terminal.Section(w, fmt.Sprintf("MODELS (top %d of %s, by steps)",
			len(models), count(meta["models"])))
		tableRows := make([][]string, 0, len(models))
		lowCoverage := false
		for _, item := range models {
			fixed := "-"
			if value, ok := floatOf(item["fixedSeconds"]); ok {
				fixed = fmt.Sprintf("%.2fs", value)
			}
			reas := "-"
			if share, ok := floatOf(item["reasoningShare"]); ok {
				reas = fmt.Sprintf("%.0f%%", share*100)
			}
			steps := numberOf(item["steps"])
			timedN := numberOf(item["timedN"])
			coverage := -1.0
			if steps > 0 {
				coverage = timedN / steps * 100
			}
			if coverage >= 0 && coverage < 70 {
				lowCoverage = true
			}
			cov := "-"
			if coverage >= 0 {
				cov = fmt.Sprintf("%d%%", int(coverage))
				if timedN < 30 {
					cov += "~"
				}
			}
			tableRows = append(tableRows, []string{
				modelName(item),
				count(item["steps"]),
				text(item["weighted"]),
				text(item["median"]),
				text(item["p90"]),
				cov,
				text(item["visibleMedian"]),
				text(item["pureRate"]),
				fixed,
				reas,
			})
		}
		terminal.Table(w,
			[]string{"MODEL", "STEPS", "TOK/S", "MED", "P90", "COV", "VIS", "PURE", "FIXED", "REAS"},
			tableRows,
			[]bool{false, true, true, true, true, true, true, true, true, true},
			[]int{28, 7, 6, 6, 6, 5, 5, 6, 7, 5})
		terminal.Note(w, "tok/s weighted · med/p90 generated tok/s; ~ fewer than 30 timed steps")
		terminal.Note(w, "vis visible median · pure marginal tok/s · fixed model seconds")
		terminal.Note(w, "reas reasoning share of generated tokens")
		if lowCoverage {
			terminal.Note(w, "COVERAGE low coverage means the speed and fixed figures use a biased timed subset")
		}
		if fixedLine := fixedOverheadLine(data); fixedLine != "" {
			terminal.Line(w, "FIXED", fixedLine)
		}
	}

	terminal.Section(w, "REPORT")
	fmt.Fprintf(w, "  %s\n", htmlPath)
	fmt.Fprintf(w, "  %s\n", jsonPath)
	fmt.Fprintf(w, "  %s\n", jsPath)
}

type clockToolRow struct {
	tool   string
	calls  int64
	alloc  float64
	share  float64
	median *float64
	p90    *float64
	wait   bool
}

// printClockByTool renders the per-tool share of allocated wall-clock time.
func printClockByTool(w io.Writer, runtimeSection map[string]any) {
	rows := clockTools(runtimeSection)
	if len(rows) == 0 {
		return
	}
	terminal.Section(w, "CLOCK BY TOOL")
	tableRows := make([][]string, 0, len(rows))
	for _, row := range rows {
		kind := "work"
		if row.wait {
			kind = "wait"
		}
		tableRows = append(tableRows, []string{
			terminal.Fit(row.tool, 18),
			terminal.Count(row.calls),
			terminal.Count(int64(math.Round(row.alloc))) + "s",
			fmt.Sprintf("%.1f%%", row.share*100),
			secondsCell(row.median),
			secondsCell(row.p90),
			kind,
		})
	}
	terminal.Table(w,
		[]string{"TOOL", "CALLS", "ALLOC", "SHARE", "MED", "P90", "KIND"},
		tableRows,
		[]bool{false, true, true, true, true, true, false},
		[]int{18, 7, 10, 7, 7, 7, 4})
	terminal.Note(w, "wait = subagent runtime or user answer time, not model compute; shares use allocated step time")
}

func clockTools(runtimeSection map[string]any) []clockToolRow {
	entries := list(runtimeSection, "byTool")
	rows := make([]clockToolRow, 0, len(entries))
	for _, entry := range entries {
		item, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		alloc, ok := floatOf(item["allocatedSeconds"])
		if !ok || alloc <= 0 {
			continue
		}
		share, ok := floatOf(item["weightedShare"])
		if !ok {
			continue
		}
		row := clockToolRow{
			tool:  stringOf(item["tool"]),
			calls: int64(numberOf(item["calls"])),
			alloc: alloc,
			share: share,
		}
		if value, ok := floatOf(item["medianToolSeconds"]); ok {
			row.median = &value
		}
		if value, ok := floatOf(item["p90ToolSeconds"]); ok {
			row.p90 = &value
		}
		row.wait = row.tool == "question" || row.tool == "subagent"
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].alloc != rows[j].alloc {
			return rows[i].alloc > rows[j].alloc
		}
		return rows[i].tool < rows[j].tool
	})
	if len(rows) == 0 {
		return nil
	}
	show := 5
	shared := 0
	for _, row := range rows {
		if row.share >= 0.005 {
			shared++
		}
	}
	if shared > show {
		show = shared
	}
	if show > 8 {
		show = 8
	}
	if show < len(rows) {
		rows = rows[:show]
	}
	return rows
}

func secondsCell(value *float64) string {
	if value == nil {
		return "-"
	}
	return fmt.Sprintf("%.2fs", *value)
}

type fixedModel struct {
	name    string
	seconds float64
}

// fixedOverheadLine ranks fixed-latency overhead on coverage >= 70% models.
func fixedOverheadLine(data map[string]any) string {
	entries := list(data, "byModel")
	ranked := make([]fixedModel, 0, len(entries))
	for _, entry := range entries {
		item, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		fixed, ok := floatOf(item["fixedSeconds"])
		if !ok || fixed <= 0 {
			continue
		}
		steps := numberOf(item["steps"])
		timedN := numberOf(item["timedN"])
		if steps <= 0 || timedN/steps < 0.7 {
			continue
		}
		if low, _ := item["lowSample"].(bool); low {
			continue
		}
		ranked = append(ranked, fixedModel{name: modelName(item), seconds: fixed * timedN})
	}
	if len(ranked) == 0 {
		return ""
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].seconds != ranked[j].seconds {
			return ranked[i].seconds > ranked[j].seconds
		}
		return ranked[i].name < ranked[j].name
	})
	if len(ranked) > 3 {
		ranked = ranked[:3]
	}
	parts := make([]string, 0, len(ranked))
	for _, item := range ranked {
		parts = append(parts, durationCell(item.seconds)+" "+terminal.Fit(item.name, 20))
	}
	const suffix = " (coverage >= 70%)"
	const valueLimit = 92 // 100 columns minus the 8-column FIXED label
	for len(parts) > 1 && len(strings.Join(parts, " · "))+len(suffix) > valueLimit {
		parts = parts[:len(parts)-1]
	}
	return strings.Join(parts, " · ") + suffix
}

func durationCell(seconds float64) string {
	switch {
	case seconds < 60:
		return fmt.Sprintf("%.0fs", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%.1fm", seconds/60)
	default:
		return fmt.Sprintf("%.1fh", seconds/3600)
	}
}

// topModels returns the byModel entries with the most steps, up to limit.
func modelName(item map[string]any) string {
	if name := stringOf(item["short"]); name != "" {
		return name
	}
	if name := stringOf(item["model"]); name != "" {
		return name
	}
	return "(unknown)"
}

func topModels(data map[string]any, limit int) []map[string]any {
	entries := list(data, "byModel")
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		if object, ok := entry.(map[string]any); ok {
			out = append(out, object)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return numberOf(out[i]["steps"]) > numberOf(out[j]["steps"])
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// object returns a nested object, tolerating a missing or mistyped section.
func object(data map[string]any, key string) map[string]any {
	if value, ok := data[key].(map[string]any); ok {
		return value
	}
	return map[string]any{}
}

// list returns a nested list, tolerating a missing section.
func list(data map[string]any, key string) []any {
	if value, ok := data[key].([]any); ok {
		return value
	}
	return nil
}

// numberOf converts a schema number to float64 (0 when missing).
func numberOf(value any) float64 {
	converted, _ := floatOf(value)
	return converted
}

// floatOf converts a schema number to float64.
func floatOf(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case uint64:
		return float64(v), true
	default:
		return 0, false
	}
}

// number renders a schema number without a trailing ".0".
func number(value any) string {
	switch v := value.(type) {
	case nil:
		return "0"
	case int:
		return fmt.Sprintf("%d", v)
	case int64:
		return fmt.Sprintf("%d", v)
	case int32:
		return fmt.Sprintf("%d", v)
	case uint64:
		return fmt.Sprintf("%d", v)
	case float64:
		return trimFloat(v)
	case float32:
		return trimFloat(float64(v))
	case string:
		return v
	default:
		return fmt.Sprintf("%v", v)
	}
}

// text renders an optional number the way Python prints it, with "-" for null.
func text(value any) string {
	if value == nil {
		return "-"
	}
	return number(value)
}

// groupThousands inserts "," separators into the integer part of a number.
func groupThousands(raw string) string {
	negative := strings.HasPrefix(raw, "-")
	if negative {
		raw = raw[1:]
	}
	dot := strings.IndexByte(raw, '.')
	whole := raw
	fraction := ""
	if dot >= 0 {
		whole = raw[:dot]
		fraction = raw[dot:]
	}
	var b strings.Builder
	for i, digit := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(digit)
	}
	out := b.String() + fraction
	if negative {
		return "-" + out
	}
	return out
}

// money renders a cost with two decimals and thousands separators, like
// Python's f"${value:,.2f}".
func money(value float64) string {
	return groupThousands(fmt.Sprintf("%.2f", value))
}

// trimFloat prints a float the way Python's str() prints a summary value.
func trimFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// stringOf renders a string field.
func stringOf(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}
