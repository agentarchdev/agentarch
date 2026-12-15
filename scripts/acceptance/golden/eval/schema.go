// Package eval implements the golden-set evaluation harness: card and lesson
// fixtures, the local Docker runner, blind-grading packets and reporting.
//
// The package intentionally keeps production cards and GitHub out of the loop:
// every run clones a local bare repository built from the fixture source and
// talks to a local fake GitHub server.
package eval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v3"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// Card is one golden card. The body is the only text the harness sees; the
// rubric and expected outcome belong to the grader.
type Card struct {
	ID                 string   `yaml:"id"`
	Group              string   `yaml:"group"`
	Split              string   `yaml:"split"`
	BaseCommit         string   `yaml:"base_commit"`
	Title              string   `yaml:"title"`
	Body               string   `yaml:"body"`
	Rubric             []string `yaml:"rubric"`
	RequiredAssertions []string `yaml:"required_assertions"`
	ExpectedOutcome    string   `yaml:"expected_outcome"`
}

// Fixture describes the golden fixture repository template and pinned commit.
type Fixture struct {
	Path         string `yaml:"path"`
	BaseCommit   string `yaml:"base_commit"`
	OriginBranch string `yaml:"origin_branch"`
}

// Lessons names the frozen lesson directories for the two lesson-bearing arms.
type Lessons struct {
	OnDir       string `yaml:"on_dir"`
	NegativeDir string `yaml:"negative_dir"`
}

// Matrix defines the run grid.
type Matrix struct {
	Repetitions int            `yaml:"repetitions"`
	Arms        []string       `yaml:"arms"`
	TrainArms   []string       `yaml:"train_arms"`
	HeldOutArms []string       `yaml:"held_out_arms"`
	Expected    ExpectedCounts `yaml:"expected"`
}

// ExpectedCounts pins the approved matrix so a card edit cannot silently
// change the number of runs.
type ExpectedCounts struct {
	Cards        int `yaml:"cards"`
	TrainCards   int `yaml:"train_cards"`
	HeldOutCards int `yaml:"held_out_cards"`
	TrainRuns    int `yaml:"train_runs"`
	HeldOutRuns  int `yaml:"held_out_runs"`
	TotalRuns    int `yaml:"total_runs"`
}

// Limits are the per-run and sweep caps.
type Limits struct {
	HarnessTimeout  Duration `yaml:"harness_timeout"`
	PerRunBudgetUSD float64  `yaml:"per_run_budget_usd"`
	SweepBudgetUSD  float64  `yaml:"sweep_budget_usd"`
}

// RuntimeConfig holds the local preview URLs and scheduling knobs.
type RuntimeConfig struct {
	GatewayURL      string `yaml:"gateway_url"`
	LiteLLMAdminURL string `yaml:"litellm_admin_url"`
	Concurrency     int    `yaml:"concurrency"`
	OrderSeed       string `yaml:"order_seed"`
}

// Manifest is the sweep manifest.
type Manifest struct {
	Schema        int           `yaml:"schema"`
	Name          string        `yaml:"name"`
	Model         string        `yaml:"model"`
	Image         string        `yaml:"image"`
	Agent         string        `yaml:"agent"`
	Workspace     string        `yaml:"workspace"`
	Repository    string        `yaml:"repository"`
	CardURLPrefix string        `yaml:"card_url_prefix"`
	Instructions  string        `yaml:"instructions"`
	Fixture       Fixture       `yaml:"fixture"`
	CardsDir      string        `yaml:"cards_dir"`
	Lessons       Lessons       `yaml:"lessons"`
	Matrix        Matrix        `yaml:"matrix"`
	Limits        Limits        `yaml:"limits"`
	Runtime       RuntimeConfig `yaml:"runtime"`
}

// Duration is a time.Duration decoded from Go duration strings such as "15m".
type Duration struct {
	time.Duration
}

// UnmarshalYAML decodes a duration string.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var raw string
	if err := node.Decode(&raw); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("must be a duration such as 15m: %w", err)
	}
	if parsed <= 0 {
		return errors.New("must be positive")
	}
	d.Duration = parsed
	return nil
}

// LessonFixture is one frozen lesson file in the platform lesson schema.
type LessonFixture struct {
	ID         string           `yaml:"id" json:"id"`
	Workspace  string           `yaml:"workspace" json:"workspace"`
	Role       string           `yaml:"role" json:"role"`
	Trigger    string           `yaml:"trigger" json:"trigger"`
	AppliesTo  lesson.AppliesTo `yaml:"applies_to" json:"applies_to"`
	Sources    []lesson.Source  `yaml:"sources" json:"sources"`
	Text       string           `yaml:"text" json:"text"`
	CreatedAt  time.Time        `yaml:"created_at" json:"created_at"`
	ExpiresAt  time.Time        `yaml:"expires_at" json:"expires_at"`
	Author     string           `yaml:"author" json:"author"`
	Supersedes string           `yaml:"supersedes,omitempty" json:"supersedes,omitempty"`
	ReviewedBy string           `yaml:"-" json:"reviewed_by"`
	Digest     string           `yaml:"-" json:"digest"`
}

// Bundle is a loaded and validated manifest, card set and lesson set.
type Bundle struct {
	Root     string
	Manifest Manifest
	Cards    []Card
	// Lessons maps an arm name (on, negative) to its frozen lessons. The off
	// arm has no entry.
	Lessons map[string][]LessonFixture
}

const (
	// evaluationStage is the stage the platform selector sees for a coding
	// run. The frozen fixture lessons target this stage.
	evaluationStage = "in_progress"
)

var (
	idPattern       = regexp.MustCompile(`^G-[0-9]{2}$`)
	commitPattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	imagePattern    = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	opaqueIDPattern = regexp.MustCompile(`^golden-[0-9a-f]{16}$`)
	allowedGroups   = map[string]bool{"test-only": true, "bug-fix": true, "feature-edge": true, "refactor": true}
	allowedSplits   = map[string]bool{"train": true, "held-out": true}
	allowedArmNames = map[string]bool{"off": true, "on": true, "negative": true}
	fixtureRoles    = map[string]bool{"implementation": true}
	fixtureStages   = map[string]bool{"in_progress": true}
)

// LoadBundle reads and validates the golden directory rooted at root.
func LoadBundle(root string) (*Bundle, error) {
	root = filepath.Clean(root)
	manifest, err := LoadManifest(filepath.Join(root, "manifest.yaml"))
	if err != nil {
		return nil, err
	}
	cards, err := LoadCards(filepath.Join(root, manifest.CardsDir))
	if err != nil {
		return nil, err
	}
	lessonsByArm := make(map[string][]LessonFixture)
	for arm, dir := range map[string]string{
		"on":       manifest.Lessons.OnDir,
		"negative": manifest.Lessons.NegativeDir,
	} {
		items, err := LoadLessons(filepath.Join(root, dir))
		if err != nil {
			return nil, fmt.Errorf("%s lessons: %w", arm, err)
		}
		lessonsByArm[arm] = items
	}
	b := &Bundle{Root: root, Manifest: manifest, Cards: cards, Lessons: lessonsByArm}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return b, nil
}

// LoadManifest decodes and validates one manifest file.
func LoadManifest(path string) (Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, fmt.Errorf("manifest %s: %w", path, err)
	}
	return m, nil
}

// Validate rejects a malformed manifest.
func (m Manifest) Validate() error {
	var problems []string
	require := func(field, value string) {
		if strings.TrimSpace(value) == "" {
			problems = append(problems, field+" is required")
		}
	}
	if m.Schema != 1 {
		problems = append(problems, fmt.Sprintf("schema = %d, want 1", m.Schema))
	}
	require("name", m.Name)
	require("model", m.Model)
	require("agent", m.Agent)
	require("workspace", m.Workspace)
	require("repository", m.Repository)
	require("card_url_prefix", m.CardURLPrefix)
	require("instructions", m.Instructions)
	require("fixture.path", m.Fixture.Path)
	require("fixture.origin_branch", m.Fixture.OriginBranch)
	if !commitPattern.MatchString(m.Fixture.BaseCommit) {
		problems = append(problems, "fixture.base_commit must be a 40-character lowercase hex commit")
	}
	if !imagePattern.MatchString(m.Image) {
		problems = append(problems, "image must be digest-pinned with @sha256:<64 hex>")
	}
	require("cards_dir", m.CardsDir)
	require("lessons.on_dir", m.Lessons.OnDir)
	require("lessons.negative_dir", m.Lessons.NegativeDir)
	if m.Matrix.Repetitions <= 0 {
		problems = append(problems, "matrix.repetitions must be positive")
	}
	seen := make(map[string]bool)
	for _, arm := range m.Matrix.Arms {
		if !allowedArmNames[arm] {
			problems = append(problems, fmt.Sprintf("matrix.arms has unknown arm %q", arm))
		}
		if seen[arm] {
			problems = append(problems, fmt.Sprintf("matrix.arms repeats %q", arm))
		}
		seen[arm] = true
	}
	for _, required := range []string{"off", "on", "negative"} {
		if !seen[required] {
			problems = append(problems, fmt.Sprintf("matrix.arms must include %q", required))
		}
	}
	checkArms := func(field string, arms []string, wantNegative bool) {
		present := make(map[string]bool)
		for _, arm := range arms {
			if !allowedArmNames[arm] {
				problems = append(problems, fmt.Sprintf("%s has unknown arm %q", field, arm))
			}
			if !seen[arm] {
				problems = append(problems, fmt.Sprintf("%s names %q which is not in matrix.arms", field, arm))
			}
			if present[arm] {
				problems = append(problems, fmt.Sprintf("%s repeats %q", field, arm))
			}
			present[arm] = true
		}
		if !present["off"] || !present["on"] {
			problems = append(problems, fmt.Sprintf("%s must include off and on", field))
		}
		if wantNegative && !present["negative"] {
			problems = append(problems, fmt.Sprintf("%s must include the negative-control arm", field))
		}
	}
	checkArms("matrix.train_arms", m.Matrix.TrainArms, true)
	checkArms("matrix.held_out_arms", m.Matrix.HeldOutArms, false)
	if m.Limits.HarnessTimeout.Duration <= 0 {
		problems = append(problems, "limits.harness_timeout must be positive")
	}
	if m.Limits.PerRunBudgetUSD <= 0 {
		problems = append(problems, "limits.per_run_budget_usd must be positive")
	}
	if m.Limits.SweepBudgetUSD <= 0 {
		problems = append(problems, "limits.sweep_budget_usd must be positive")
	}
	if m.Limits.PerRunBudgetUSD > m.Limits.SweepBudgetUSD {
		problems = append(problems, "limits.per_run_budget_usd must not exceed the sweep budget")
	}
	require("runtime.gateway_url", m.Runtime.GatewayURL)
	require("runtime.litellm_admin_url", m.Runtime.LiteLLMAdminURL)
	require("runtime.order_seed", m.Runtime.OrderSeed)
	if m.Runtime.Concurrency <= 0 {
		problems = append(problems, "runtime.concurrency must be positive")
	}
	expected := m.Matrix.Expected
	if expected.Cards <= 0 || expected.TrainCards <= 0 || expected.HeldOutCards <= 0 ||
		expected.TrainRuns <= 0 || expected.HeldOutRuns <= 0 || expected.TotalRuns <= 0 {
		problems = append(problems, "matrix.expected counts must all be positive")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// LoadCards reads and validates every YAML card in dir.
func LoadCards(dir string) ([]Card, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read cards directory: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("no card YAML files in %s", dir)
	}
	seen := make(map[string]bool)
	cards := make([]Card, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read card %s: %w", name, err)
		}
		var card Card
		decoder := yaml.NewDecoder(bytes.NewReader(raw))
		decoder.KnownFields(true)
		if err := decoder.Decode(&card); err != nil {
			return nil, fmt.Errorf("parse card %s: %w", name, err)
		}
		if err := card.Validate(); err != nil {
			return nil, fmt.Errorf("card %s: %w", name, err)
		}
		if card.ID+".yaml" != name {
			return nil, fmt.Errorf("card %s: id %q must match the filename", name, card.ID)
		}
		if seen[card.ID] {
			return nil, fmt.Errorf("card %s: duplicate id %q", name, card.ID)
		}
		seen[card.ID] = true
		cards = append(cards, card)
	}
	return cards, nil
}

// Validate rejects a malformed card.
func (c Card) Validate() error {
	var problems []string
	if !idPattern.MatchString(c.ID) {
		problems = append(problems, "id must look like G-01")
	}
	if !allowedGroups[c.Group] {
		problems = append(problems, fmt.Sprintf("group %q is not one of test-only, bug-fix, feature-edge, refactor", c.Group))
	}
	if !allowedSplits[c.Split] {
		problems = append(problems, fmt.Sprintf("split %q is not train or held-out", c.Split))
	}
	if !commitPattern.MatchString(c.BaseCommit) {
		problems = append(problems, "base_commit must be a 40-character lowercase hex commit")
	}
	if strings.TrimSpace(c.Title) == "" {
		problems = append(problems, "title is required")
	}
	if strings.TrimSpace(c.Body) == "" {
		problems = append(problems, "body is required")
	}
	if len(c.Rubric) < 2 {
		problems = append(problems, "rubric must contain at least two observable criteria")
	}
	for i, item := range c.Rubric {
		if strings.TrimSpace(item) == "" {
			problems = append(problems, fmt.Sprintf("rubric[%d] is empty", i))
		}
	}
	if len(c.RequiredAssertions) == 0 {
		problems = append(problems, "required_assertions must not be empty")
	}
	for i, item := range c.RequiredAssertions {
		if strings.TrimSpace(item) == "" {
			problems = append(problems, fmt.Sprintf("required_assertions[%d] is empty", i))
		}
	}
	if strings.TrimSpace(c.ExpectedOutcome) == "" {
		problems = append(problems, "expected_outcome is required")
	}
	// A card must not mention the evaluation or its arms: the card text is
	// what the harness sees, and it should read like a normal request.
	lower := strings.ToLower(c.Title + "\n" + c.Body)
	for _, forbidden := range []string{"held-out", "negative control", "lessons off", "lessons on", "golden set", "golden-set"} {
		if strings.Contains(lower, forbidden) {
			problems = append(problems, fmt.Sprintf("card text must not mention %q", forbidden))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// LoadLessons reads and validates one frozen lesson directory using the
// platform lesson schema, lint and time checks.
func LoadLessons(dir string) ([]LessonFixture, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read lesson directory: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("no lesson files in %s", dir)
	}
	if len(names) > lesson.MaxFiles {
		return nil, fmt.Errorf("%d lesson files, at most %d", len(names), lesson.MaxFiles)
	}
	now := time.Now().UTC()
	seen := make(map[string]bool)
	items := make([]LessonFixture, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read lesson %s: %w", name, err)
		}
		if len(raw) > lesson.MaxFileBytes {
			return nil, fmt.Errorf("lesson %s is %d bytes, at most %d", name, len(raw), lesson.MaxFileBytes)
		}
		var item LessonFixture
		decoder := yaml.NewDecoder(bytes.NewReader(raw))
		decoder.KnownFields(true)
		if err := decoder.Decode(&item); err != nil {
			return nil, fmt.Errorf("parse lesson %s: %w", name, err)
		}
		fileID := strings.TrimSuffix(name, ".yaml")
		if err := validateLessonFixture(fileID, &item, now); err != nil {
			return nil, fmt.Errorf("lesson %s: %w", name, err)
		}
		if seen[item.ID] {
			return nil, fmt.Errorf("lesson %s: duplicate id %q", name, item.ID)
		}
		seen[item.ID] = true
		sum := sha256.Sum256(raw)
		item.Digest = hex.EncodeToString(sum[:])
		items = append(items, item)
	}
	return items, nil
}

func validateLessonFixture(fileID string, item *LessonFixture, now time.Time) error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	if err := lesson.CheckID(item.ID); err != nil {
		add("id: %v", err)
	} else if item.ID != fileID {
		add("id %q must match the filename %q", item.ID, fileID+".yaml")
	}
	if item.Workspace == "" {
		add("workspace is required")
	}
	if err := lesson.CheckRole(item.Role, fixtureRoles); err != nil {
		add("role: %v", err)
	}
	if err := lesson.CheckTrigger(item.Trigger); err != nil {
		add("trigger: %v", err)
	}
	if err := lesson.CheckAuthor(item.Author); err != nil {
		add("author: %v", err)
	}
	for i, stage := range item.AppliesTo.Stages {
		if err := lesson.CheckStage(stage, fixtureStages); err != nil {
			add("applies_to.stages[%d]: %v", i, err)
		}
	}
	for i, pattern := range item.AppliesTo.Paths {
		if err := lesson.CheckPath(pattern); err != nil {
			add("applies_to.paths[%d]: %v", i, err)
		}
	}
	if len(item.Sources) == 0 {
		add("sources must contain at least one source")
	}
	for i, source := range item.Sources {
		if item.ReviewedBy == "" && strings.TrimSpace(source.ReviewedBy) != "" {
			item.ReviewedBy = source.ReviewedBy
		}
		for _, violation := range lesson.CheckSource(i, source, now) {
			add("%s.%s: %s", violation.Field, violation.Rule, violation.Message)
		}
	}
	for _, violation := range lesson.LintText(item.Text) {
		add("text.%s: %s", violation.Rule, violation.Message)
	}
	for _, violation := range lesson.CheckTimes(item.CreatedAt, item.ExpiresAt, now) {
		add("%s.%s: %s", violation.Field, violation.Rule, violation.Message)
	}
	if err := lesson.CheckSupersedes(item.ID, item.Supersedes); err != nil {
		add("supersedes: %v", err)
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// Validate checks set-level invariants: card coverage, commit agreement,
// lesson uniqueness, arm matching and cap bounds.
func (b *Bundle) Validate() error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	if len(b.Cards) != b.Manifest.Matrix.Expected.Cards {
		add("cards = %d, manifest expects %d", len(b.Cards), b.Manifest.Matrix.Expected.Cards)
	}
	groupTrain := make(map[string]int)
	groupHeld := make(map[string]int)
	train, held := 0, 0
	seen := make(map[string]bool)
	for _, card := range b.Cards {
		if seen[card.ID] {
			add("duplicate card id %s", card.ID)
		}
		seen[card.ID] = true
		if card.BaseCommit != b.Manifest.Fixture.BaseCommit {
			add("card %s base_commit %s does not match fixture.base_commit %s", card.ID, card.BaseCommit, b.Manifest.Fixture.BaseCommit)
		}
		if card.Split == "train" {
			train++
			groupTrain[card.Group]++
		} else {
			held++
			groupHeld[card.Group]++
		}
	}
	if train != b.Manifest.Matrix.Expected.TrainCards {
		add("train cards = %d, manifest expects %d", train, b.Manifest.Matrix.Expected.TrainCards)
	}
	if held != b.Manifest.Matrix.Expected.HeldOutCards {
		add("held-out cards = %d, manifest expects %d", held, b.Manifest.Matrix.Expected.HeldOutCards)
	}
	for _, group := range []string{"test-only", "bug-fix", "feature-edge", "refactor"} {
		if groupTrain[group] != 4 {
			add("group %s has %d training cards, want 4", group, groupTrain[group])
		}
		if groupHeld[group] != 2 {
			add("group %s has %d held-out cards, want 2", group, groupHeld[group])
		}
	}
	// Lessons must be unique across arms and match in count and approximate
	// length so the negative control isolates relevance rather than prompt size.
	allLessons := make(map[string]string)
	for arm, items := range b.Lessons {
		if len(items) > 8 {
			add("arm %s has %d lessons, at most 8", arm, len(items))
		}
		totalChars := 0
		for _, item := range items {
			if previous, ok := allLessons[item.ID]; ok {
				add("lesson id %s is used by both %s and %s", item.ID, previous, arm)
			}
			allLessons[item.ID] = arm
			if len(item.Text) > 600 {
				add("lesson %s text is %d chars, at most 600", item.ID, len(item.Text))
			}
			totalChars += len(item.Text)
		}
		if totalChars > 4000 {
			add("arm %s total lesson text is %d chars, at most 4000", arm, totalChars)
		}
	}
	on, negative := b.Lessons["on"], b.Lessons["negative"]
	if len(on) == 0 || len(negative) == 0 {
		add("both on and negative lesson sets are required")
	} else if len(on) != len(negative) {
		add("on arm has %d lessons and negative arm has %d; they must match", len(on), len(negative))
	} else {
		onTotal, negTotal := 0, 0
		for _, item := range on {
			onTotal += len(item.Text)
		}
		for _, item := range negative {
			negTotal += len(item.Text)
		}
		larger := onTotal
		if negTotal > larger {
			larger = negTotal
		}
		if larger > 0 && absInt(onTotal-negTotal)*100 > larger*25 {
			add("lesson text length differs by more than 25%%: on=%d negative=%d", onTotal, negTotal)
		}
	}
	now := time.Now().UTC()
	for _, arm := range []string{"on", "negative"} {
		if len(b.Lessons[arm]) == 0 {
			continue
		}
		if _, err := b.SelectLessons(arm, now); err != nil {
			add("%s selector: %v", arm, err)
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func (f LessonFixture) platformLesson() lesson.Lesson {
	return lesson.Lesson{
		ID: f.ID, Workspace: f.Workspace, Role: f.Role, Trigger: f.Trigger,
		AppliesTo: f.AppliesTo, Sources: f.Sources, Text: f.Text,
		CreatedAt: f.CreatedAt, ExpiresAt: f.ExpiresAt, Author: f.Author,
		Supersedes: f.Supersedes, Digest: f.Digest,
	}
}

// SelectLessons runs the platform's real selector for the evaluation role and
// stage over one arm's frozen lessons. It fails closed if the selector drops
// any approved fixture lesson, so the evaluated arm cannot silently shrink.
func (b *Bundle) SelectLessons(arm string, now time.Time) ([]lesson.Selected, error) {
	if arm == "off" {
		return nil, nil
	}
	items, ok := b.Lessons[arm]
	if !ok {
		return nil, fmt.Errorf("unknown lesson arm %q", arm)
	}
	lessons := make([]lesson.Lesson, 0, len(items))
	for _, item := range items {
		lessons = append(lessons, item.platformLesson())
	}
	selection := lesson.Select(lesson.Input{
		Lessons: lessons,
		Role:    b.Manifest.Agent,
		Stage:   evaluationStage,
		Now:     now,
	})
	if len(selection.Lessons) != len(items) {
		parts := make([]string, 0, len(selection.Dropped))
		for _, dropped := range selection.Dropped {
			detail := dropped.Rule
			if dropped.Detail != "" {
				detail += " (" + dropped.Detail + ")"
			}
			parts = append(parts, dropped.ID+": "+detail)
		}
		return nil, fmt.Errorf("arm %s selector selected %d of %d frozen lessons; dropped: %s", arm, len(selection.Lessons), len(items), strings.Join(parts, "; "))
	}
	return selection.Lessons, nil
}

// SerializeLessons builds the JSON value the wrapper reads from
// AGENTARCH_LESSONS for an arm. The off arm serializes as an empty string.
// The on and negative arms are selected through internal/lesson.Select with
// the evaluation role and stage, then rendered in the wrapper's flat shape.
func (b *Bundle) SerializeLessons(arm string) (string, error) {
	selected, err := b.SelectLessons(arm, time.Now().UTC())
	if err != nil {
		return "", err
	}
	if arm == "off" {
		return "", nil
	}
	type payload struct {
		ID         string `json:"id"`
		ReviewedBy string `json:"reviewed_by"`
		Text       string `json:"text"`
	}
	out := make([]payload, 0, len(selected))
	total := 0
	for _, chosen := range selected {
		text := chosen.Text
		if total+len([]rune(text)) > 4000 {
			return "", fmt.Errorf("arm %s lessons exceed the wrapper's 4000-character total", arm)
		}
		total += len([]rune(text))
		reviewedBy := chosen.Ref.ReviewedBy
		if reviewedBy == "" && len(chosen.Lesson.Sources) > 0 {
			reviewedBy = chosen.Lesson.Sources[0].ReviewedBy
		}
		id := chosen.Ref.ID
		if id == "" {
			id = chosen.Lesson.ID
		}
		out = append(out, payload{ID: id, ReviewedBy: reviewedBy, Text: text})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// RunSpec is one planned evaluation run.
type RunSpec struct {
	// RunID is the host-side unique id for artifacts, containers and keys. It
	// is opaque and never reaches the model.
	RunID string
	// WrapperRunID is the opaque, arm-neutral id the wrapper sees as
	// AGENTARCH_RUN_ID and embeds in its branch name. It is shared across the
	// arms of the same card and repetition so model-visible inputs differ only
	// by the lessons.
	WrapperRunID string
	CardID       string
	Group        string
	Split        string
	Arm          string
	Repetition   int
	OrderIndex   int
}

// Plan is the expanded, deterministically ordered run matrix.
type Plan struct {
	Runs   []RunSpec
	Counts PlanCounts
	Seed   string
}

// PlanCounts summarizes an expansion for dry-run output.
type PlanCounts struct {
	Cards        int
	TrainCards   int
	HeldOutCards int
	TrainRuns    int
	HeldOutRuns  int
	TotalRuns    int
	ByArm        map[string]int
	ByGroup      map[string]int
}

// Expand builds the run matrix and compares it to the manifest's expected
// counts. The order is shuffled with a stable seed so arms and cards interleave
// across the sweep.
func (b *Bundle) Expand() (Plan, error) {
	m := b.Manifest
	var runs []RunSpec
	counts := PlanCounts{
		ByArm:   make(map[string]int),
		ByGroup: make(map[string]int),
	}
	for _, card := range b.Cards {
		arms := m.Matrix.TrainArms
		if card.Split == "held-out" {
			arms = m.Matrix.HeldOutArms
		}
		if card.Split == "train" {
			counts.TrainCards++
		} else {
			counts.HeldOutCards++
		}
		for _, arm := range arms {
			for rep := 1; rep <= m.Matrix.Repetitions; rep++ {
				repText := strconv.Itoa(rep)
				spec := RunSpec{
					// The host-side id is unique per planned run and does not
					// spell out the card, arm or repetition.
					RunID:        opaqueID("run", m.Runtime.OrderSeed, card.ID, arm, repText),
					WrapperRunID: opaqueID("wrapper", m.Runtime.OrderSeed, card.ID, repText),
					CardID:       card.ID,
					Group:        card.Group,
					Split:        card.Split,
					Arm:          arm,
					Repetition:   rep,
				}
				runs = append(runs, spec)
				counts.ByArm[arm]++
				counts.ByGroup[card.Group]++
				if card.Split == "train" {
					counts.TrainRuns++
				} else {
					counts.HeldOutRuns++
				}
			}
		}
	}
	counts.Cards = len(b.Cards)
	counts.TotalRuns = len(runs)
	// Validate that every split arm names a lesson set (off intentionally has
	// none).
	for _, arm := range append(append([]string{}, m.Matrix.TrainArms...), m.Matrix.HeldOutArms...) {
		if arm != "off" && len(b.Lessons[arm]) == 0 {
			return Plan{}, fmt.Errorf("arm %q has no lessons", arm)
		}
	}
	expected := m.Matrix.Expected
	if counts.Cards != expected.Cards || counts.TrainCards != expected.TrainCards ||
		counts.HeldOutCards != expected.HeldOutCards || counts.TrainRuns != expected.TrainRuns ||
		counts.HeldOutRuns != expected.HeldOutRuns || counts.TotalRuns != expected.TotalRuns {
		return Plan{}, fmt.Errorf("expanded matrix = cards %d (train %d, held-out %d), runs %d (train %d, held-out %d); manifest expects cards %d (train %d, held-out %d), runs %d (train %d, held-out %d)",
			counts.Cards, counts.TrainCards, counts.HeldOutCards, counts.TotalRuns, counts.TrainRuns, counts.HeldOutRuns,
			expected.Cards, expected.TrainCards, expected.HeldOutCards, expected.TotalRuns, expected.TrainRuns, expected.HeldOutRuns)
	}
	seed := m.Runtime.OrderSeed
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(seed))
	rng := rand.New(rand.NewSource(int64(hash.Sum64())))
	rng.Shuffle(len(runs), func(i, j int) {
		runs[i], runs[j] = runs[j], runs[i]
	})
	for index := range runs {
		runs[index].OrderIndex = index
	}
	if err := validatePlan(runs); err != nil {
		return Plan{}, err
	}
	return Plan{Runs: runs, Counts: counts, Seed: seed}, nil
}

func validatePlan(runs []RunSpec) error {
	seen := make(map[string]bool, len(runs))
	wrappers := make(map[string]bool)
	for _, run := range runs {
		if seen[run.RunID] {
			return fmt.Errorf("duplicate run id %s", run.RunID)
		}
		seen[run.RunID] = true
		if !opaqueIDPattern.MatchString(run.RunID) {
			return fmt.Errorf("run id %q is not an opaque golden id", run.RunID)
		}
		if !opaqueIDPattern.MatchString(run.WrapperRunID) {
			return fmt.Errorf("wrapper run id %q is not an opaque golden id", run.WrapperRunID)
		}
		if strings.Contains(run.WrapperRunID, run.Arm) || strings.Contains(run.WrapperRunID, run.CardID) {
			return fmt.Errorf("wrapper run id %q exposes its card or arm", run.WrapperRunID)
		}
		wrappers[run.WrapperRunID] = true
	}
	if len(wrappers) == 0 && len(runs) > 0 {
		return errors.New("plan has no wrapper run ids")
	}
	return nil
}

// opaqueID derives a short deterministic opaque identifier from a domain and
// its parts. The hex digest hides the card, arm and repetition while keeping
// plan expansion reproducible for a fixed seed.
func opaqueID(domain string, parts ...string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(domain))
	for _, part := range parts {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(part))
	}
	return "golden-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// CardByID returns the card with the given id.
func (b *Bundle) CardByID(id string) (Card, bool) {
	for _, card := range b.Cards {
		if card.ID == id {
			return card, true
		}
	}
	return Card{}, false
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
