package tools

import (
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"viktor/internal/client"
	"viktor/internal/memory"
	"viktor/internal/verifier"
)

// calSample is one retrospective observation of a closed card.
type calSample struct {
	card     int
	sha      string
	title    string
	semantic float64
	exact    float64
	coverage float64 // covered/total anchors
	total    int
	note     string // non-empty (other than missed=N) → excluded from distributions
}

func (s calSample) counted() bool { return s.note == "" || strings.HasPrefix(s.note, "missed=") }

// Calibration of the trajectory drift metric (card #1698, ADR 0006 §5):
// the operator is run retrospectively over the closed MMU theme cards
// (#1660–#1679) — correct implementations by construction (accepted,
// merged, CI-green). All of them must score "not in drift"; their
// semantic/exact/coverage distributions bound the thresholds from below.
//
// Run (live Ollama + Qdrant + tracker):
//
//	VIKUNJA_URL=http://localhost:13456 VIKUNJA_TOKEN=... \
//	VIKTOR_QDRANT_TEST_URL=http://localhost:16333 \
//	go test ./internal/tools -run TestLiveTrajectoryCalibration -update-calibration -v
//
// -update-calibration refreshes docs/TRAJECTORY-CALIBRATION.md; without
// the flag the test only logs the numbers (regression-watchable).
func TestLiveTrajectoryCalibration(t *testing.T) {
	url := os.Getenv("VIKUNJA_URL")
	token := os.Getenv("VIKUNJA_TOKEN")
	if url == "" || token == "" {
		t.Skip("live test: set VIKUNJA_URL and VIKUNJA_TOKEN")
	}
	qdrantURL := os.Getenv("VIKTOR_QDRANT_TEST_URL")
	if qdrantURL == "" {
		qdrantURL = "http://localhost:16333"
	}
	const (
		ollamaURL   = "http://localhost:11434"
		model       = "bge-m3"
		collection  = "viktor_trajectory_calibration"
		repo        = "../.."
		datasetFrom = 1660
		datasetTo   = 1679
	)

	api := client.New(url, token, 0)
	ctx := context.Background()

	// Dedicated collection: calibration must not touch the production
	// anchor space (ADR 0003 hygiene).
	v := verifier.New(verifier.Config{
		Instance:   "calibration",
		QdrantURL:  qdrantURL,
		OllamaURL:  ollamaURL,
		EmbedModel: model,
		Collection: collection,
	}, api, memory.NewOllama(ollamaURL), memory.NewQdrant(qdrantURL, os.Getenv("VIKTOR_MEMORY_QDRANT_API_KEY")), verifier.GitDiff, nil)

	var samples []calSample
	for card := datasetFrom; card <= datasetTo; card++ {
		var task map[string]any
		if err := api.GetTask(ctx, card, &task); err != nil {
			samples = append(samples, calSample{card: card, note: "task unavailable"})
			continue
		}
		title, _ := task["title"].(string)
		desc, _ := task["description"].(string)
		sha, err := cardCommit(repo, card)
		if err != nil {
			samples = append(samples, calSample{card: card, title: title, note: "no commit found"})
			continue
		}
		diff, err := gitShow(ctx, repo, sha)
		if err != nil {
			samples = append(samples, calSample{card: card, title: title, sha: short(sha), note: "diff unavailable"})
			continue
		}
		verdict, err := v.Verify(ctx, card, diff)
		if err != nil {
			t.Skipf("semantic backend unavailable: %v", err)
		}
		anchors := verifier.Anchors(title, desc)
		covered, missed := verifier.AnchorCoverage(anchors, diff)
		ratio := 0.0
		if len(anchors) > 0 {
			ratio = float64(len(covered)) / float64(len(anchors))
		}
		samples = append(samples, calSample{
			card: card, sha: short(sha), title: title,
			semantic: verdict.Semantic, exact: verdict.Exact,
			coverage: ratio, total: len(anchors), note: fmt.Sprintf("missed=%d", len(missed)),
		})
	}

	var sem, exa, cov []float64
	for _, s := range samples {
		if !s.counted() {
			continue // skipped cards do not enter the distributions
		}
		sem = append(sem, s.semantic)
		exa = append(exa, s.exact)
		cov = append(cov, s.coverage)
	}
	if len(sem) == 0 {
		t.Skip("no calibration samples resolved")
	}

	t.Logf("samples=%d/%d (cards %d..%d)", len(sem), datasetTo-datasetFrom+1, datasetFrom, datasetTo)
	t.Logf("semantic (correct impls): %s", dist(sem))
	t.Logf("exact     (correct impls): %s", dist(exa))
	t.Logf("coverage  (correct impls): %s", dist(cov))

	// Every correct implementation must be "not in drift" under the
	// recommended threshold — the whole point of retrospective bounds.
	// A 0.05 margin below the observed minimum: the minimum itself sits
	// ON the default 0.6 line — no margin, guaranteed false alarms.
	minSem := minOf(sem)
	recommended := round2(minSem - 0.05)
	if recommended > 0.6 {
		recommended = 0.6
	}
	t.Logf("min semantic on correct impls: %.2f → recommended drift_threshold: %.2f", minSem, recommended)

	if *updateCalibration {
		if err := writeCalibrationReport(samples, sem, exa, cov, recommended); err != nil {
			t.Fatalf("write report: %v", err)
		}
		t.Log("docs/TRAJECTORY-CALIBRATION.md refreshed")
	}
}

var updateCalibration = flag.Bool("update-calibration", false, "refresh docs/TRAJECTORY-CALIBRATION.md from the live run")

// cardCommit resolves the newest commit implementing a card
// (deterministic: --grep on the commit-message trailer, newest first).
func cardCommit(repo string, card int) (string, error) {
	for _, pat := range []string{fmt.Sprintf("card #%d)", card), fmt.Sprintf("card #%d ", card), fmt.Sprintf("(card #%d)", card)} {
		out, err := exec.Command("git", "-C", repo, "log", "--format=%H", "--grep", pat, "-n", "1").Output()
		if err == nil && strings.TrimSpace(string(out)) != "" {
			return strings.TrimSpace(string(out)), nil
		}
	}
	return "", fmt.Errorf("no commit for card %d", card)
}

func gitShow(ctx context.Context, repo, sha string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "show", "--format=", sha).Output()
	if err != nil {
		return "", fmt.Errorf("git show %s: %w", short(sha), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// dist renders min/p25/median/p75/max for a sample set.
func dist(xs []float64) string {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	p := func(q float64) float64 {
		i := int(math.Round(q * float64(len(s)-1)))
		return round2(s[i])
	}
	return fmt.Sprintf("min=%.2f p25=%.2f med=%.2f p75=%.2f max=%.2f", round2(s[0]), p(0.25), p(0.5), p(0.75), round2(s[len(s)-1]))
}

func minOf(xs []float64) float64 {
	m := xs[0]
	for _, x := range xs {
		if x < m {
			m = x
		}
	}
	return m
}

func round2(x float64) float64 { return math.Round(x*100) / 100 }

func writeCalibrationReport(samples []calSample, sem, exa, cov []float64, recommended float64) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# Калибровка метрики дрейфа траектории (card #1698)\n\n")
	fmt.Fprintf(&b, "Сгенерировано live-прогоном %s.\n\n", time.Now().UTC().Format("2006-01-02"))
	b.WriteString("```\nVIKUNJA_URL=… VIKUNJA_TOKEN=… VIKTOR_QDRANT_TEST_URL=http://localhost:16333 \\\n")
	b.WriteString("go test ./internal/tools -run TestLiveTrajectoryCalibration -update-calibration -v\n```\n\n")
	b.WriteString("Датасет: закрытые карточки темы MMU (#1660–#1679) — корректные реализации по построению (приняты, слиты, CI зелёный). Наблюдаемое каждого шага — дифф его коммита; target — якоря карточки (Anchors).\n\n")
	b.WriteString("## Построчные результаты\n\n")
	b.WriteString("| card | commit | semantic | exact | coverage | якорей | note |\n|---|---|---|---|---|---|---|\n")
	for _, s := range samples {
		fmt.Fprintf(&b, "| #%d | %s | %.2f | %.2f | %.2f | %d | %s |\n", s.card, s.sha, s.semantic, s.exact, s.coverage, s.total, s.note)
	}
	fmt.Fprintf(&b, "\n## Распределения на корректных реализациях\n\n")
	fmt.Fprintf(&b, "- semantic: %s\n- exact: %s\n- coverage: %s\n\n", dist(sem), dist(exa), dist(cov))
	fmt.Fprintf(&b, "## Пороги\n\n")
	fmt.Fprintf(&b, "- **drift_threshold = %.2f** — на 0.05 ниже минимума semantic на корректных реализациях (ограничение сверху — дефолт 0.6); все корректные прогоны обязаны быть «не в дрейфе» (ADR 0006 §5). Минимум на датасете: %.2f.\n", recommended, round2(minOf(sem)))
	b.WriteString("- exact — ненадёжный индикатор (прецедент #886: 0.02 на корректной реализации, русские якоря → Go-код); используется только как вторая нога гибрида, порог по нему не калибруется.\n\n")
	b.WriteString("## Ограничения\n\n")
	b.WriteString("- Датасет — одна тема; расширение датасета = правка диапазона карточек в тесте.\n")
	b.WriteString("- «Метрика шумная» — валидный исход: если распределения корректных реализаций пересекаются с шумом, пороги уходят вверх, оператор остаётся advisory.\n")
	b.WriteString("- Диффы шагов меньше кумулятивных диффов эпика; пороги, выведенные здесь, консервативны для эпик-масштаба.\n")
	return os.WriteFile("../../docs/TRAJECTORY-CALIBRATION.md", []byte(b.String()), 0o644)
}
