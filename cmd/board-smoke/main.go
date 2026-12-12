// Command board-smoke runs the board handoff once against a live GitHub
// project.
//
// The automated acceptance proves the platform's path against a stub; it
// cannot prove GitHub's schema, an installation token, or that a comment is
// visible immediately after it is posted. This tool is the one check a person
// runs by hand for those: it reads a card, moves it, reads it back, comments,
// reads the comment count back, and returns the card to where it started.
//
// Configuration comes from the environment because a private key must never be
// a flag value. stdout carries one JSON object for pasting into a chat;
// progress goes to stderr so stdout stays parseable.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	boardgithub "github.com/agentarchdev/agentarch/internal/board/github"
	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/config"
)

const (
	// defaultAPI is GitHub's REST base, as BOARD_API_URL defaults to. The
	// adapter appends /graphql and the token source appends its installation
	// path, so one base serves both.
	defaultAPI = "https://api.github.com"
	// requestTimeout bounds one call. A timeout on a mutation is ambiguous, so
	// the adapter reports it as unconfirmed rather than retrying: the person
	// re-reads the card instead.
	requestTimeout = 30 * time.Second
	// restoreNone is the SMOKE_RESTORE_COLUMN value that leaves the card in
	// the smoke column. It is matched exactly, so a column literally named
	// "none" is still selectable.
	restoreNone = "none"
	// steps is how many actions the run reports, including the final read.
	steps = 7
)

// settings is the tool's configuration, read once from the environment.
type settings struct {
	APIURL         string
	Project        string
	Item           string
	Column         string
	Marker         string
	RestoreColumn  string
	Token          string
	AppID          string
	InstallationID string
	PrivateKeyFile string
}

// report is the JSON object on stdout. Every field is the value observed, not
// the value requested, except MovedTo and RestoredTo, which name what the tool
// asked the board to do. An empty field means the step was not reached.
type report struct {
	API              string `json:"api"`
	Project          string `json:"project"`
	Item             string `json:"item"`
	ColumnBefore     string `json:"column_before"`
	MovedTo          string `json:"moved_to"`
	ColumnAfter      string `json:"column_after"`
	HasCommentBefore bool   `json:"has_comment_before"`
	HasCommentAfter  bool   `json:"has_comment_after"`
	RestoredTo       string `json:"restored_to"`
	ColumnFinal      string `json:"column_final"`
	Marker           string `json:"marker"`
}

func main() {
	// The whole run is a handful of calls, so a bound on the run is a guard
	// against a hung endpoint, not a policy.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cfg, err := loadConfig()
	if err != nil {
		fail(err)
	}
	if err := run(ctx, cfg, os.Stdout, os.Stderr); err != nil {
		fail(err)
	}
}

// fail reports one plain reason and exits non-zero. It never prints the
// settings, which may hold a token or a key path.
func fail(err error) {
	fmt.Fprintf(os.Stderr, "board-smoke: %v\n", err)
	os.Exit(1)
}

// loadConfig reads and validates the environment. Validation happens before
// any call, so a typo cannot half-run the check.
func loadConfig() (settings, error) {
	apiURL, err := config.BoardAPIURL()
	if err != nil {
		return settings{}, err
	}
	if apiURL == "" {
		apiURL = defaultAPI
	}

	restore, err := parseRestoreColumn(os.Getenv("SMOKE_RESTORE_COLUMN"))
	if err != nil {
		return settings{}, err
	}

	cfg := settings{
		APIURL:         apiURL,
		Project:        strings.TrimSpace(os.Getenv("SMOKE_PROJECT")),
		Item:           strings.TrimSpace(os.Getenv("SMOKE_ITEM")),
		Column:         strings.TrimSpace(os.Getenv("SMOKE_COLUMN")),
		Marker:         strings.TrimSpace(os.Getenv("SMOKE_MARKER")),
		RestoreColumn:  restore,
		Token:          strings.TrimSpace(os.Getenv("SMOKE_TOKEN")),
		AppID:          strings.TrimSpace(os.Getenv("SMOKE_APP_ID")),
		InstallationID: strings.TrimSpace(os.Getenv("SMOKE_INSTALLATION_ID")),
		PrivateKeyFile: strings.TrimSpace(os.Getenv("SMOKE_PRIVATE_KEY_FILE")),
	}

	switch {
	case cfg.Project == "":
		return settings{}, fmt.Errorf("SMOKE_PROJECT is required: the GitHub project number from the project URL")
	case cfg.Item == "":
		return settings{}, fmt.Errorf("SMOKE_ITEM is required: the project item id (PVTI_...)")
	case cfg.Column == "":
		return settings{}, fmt.Errorf("SMOKE_COLUMN is required: the column to move the card to")
	}

	// A marker unique to the run keeps the comment's dedupe honest: a marker
	// left by an earlier run must not make this one skip its post.
	if cfg.Marker == "" {
		cfg.Marker = "board-smoke-" + time.Now().UTC().Format("20060102T150405Z")
	}

	if err := checkCredentials(cfg); err != nil {
		return settings{}, err
	}
	return cfg, nil
}

// parseRestoreColumn accepts an empty value (restore to the column read at the
// start), none, or an exact column name. GitHub option names carry no
// surrounding whitespace, so one is a typo worth refusing rather than
// trimming: silently trimming could restore the card to the wrong column.
func parseRestoreColumn(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf(
			"SMOKE_RESTORE_COLUMN %q has leading or trailing whitespace; use the column name exactly, or %q to leave the card in place",
			raw, restoreNone,
		)
	}
	if strings.ContainsAny(raw, "\r\n") {
		return "", fmt.Errorf("SMOKE_RESTORE_COLUMN %q must be one line", raw)
	}
	if raw == restoreNone {
		return restoreNone, nil
	}
	return raw, nil
}

// checkCredentials refuses a partial App identity. A static token replaces all
// three App fields, so it is checked first and wins.
func checkCredentials(cfg settings) error {
	if cfg.Token != "" {
		return nil
	}
	var missing []string
	if cfg.AppID == "" {
		missing = append(missing, "SMOKE_APP_ID")
	}
	if cfg.InstallationID == "" {
		missing = append(missing, "SMOKE_INSTALLATION_ID")
	}
	if cfg.PrivateKeyFile == "" {
		missing = append(missing, "SMOKE_PRIVATE_KEY_FILE")
	}
	if len(missing) > 0 {
		return fmt.Errorf(
			"no credentials: set SMOKE_TOKEN, or all of SMOKE_APP_ID, SMOKE_INSTALLATION_ID, and SMOKE_PRIVATE_KEY_FILE (missing %s)",
			strings.Join(missing, ", "),
		)
	}
	return nil
}

// run performs the check and always writes the report, so a failure still
// shows the steps that succeeded. The error names the step that stopped it.
func run(ctx context.Context, cfg settings, stdout, stderr io.Writer) error {
	r := report{
		API:     cfg.APIURL,
		Project: cfg.Project,
		Item:    cfg.Item,
		MovedTo: cfg.Column,
		Marker:  cfg.Marker,
	}
	err := execute(ctx, cfg, &r, stderr)
	if encodeErr := json.NewEncoder(stdout).Encode(r); encodeErr != nil && err == nil {
		err = fmt.Errorf("write report: %w", encodeErr)
	}
	return err
}

// execute is the seven-step check. Each step writes its observation to the
// report and a progress line to stderr; a failure is wrapped with its step.
func execute(ctx context.Context, cfg settings, r *report, stderr io.Writer) error {
	client := &http.Client{Timeout: requestTimeout}

	token, err := resolveToken(ctx, cfg, client, stderr)
	if err != nil {
		return stepf(1, "credentials", err)
	}
	ref := board.ItemRef{Board: cfg.Project, Item: cfg.Item}
	b := boardgithub.New(boardgithub.Config{
		Endpoint: cfg.APIURL + "/graphql",
		Token:    token,
	}, client)

	before, err := b.Read(ctx, ref)
	if err != nil {
		return stepf(2, "read", err)
	}
	r.ColumnBefore = before.Column
	r.HasCommentBefore = before.HasComment
	fmt.Fprintf(stderr, "step 2/%d read: column %q, has_comment=%t\n", steps, before.Column, before.HasComment)

	if err := b.Move(ctx, ref, cfg.Column); err != nil {
		return stepf(3, fmt.Sprintf("move to %q", cfg.Column), err)
	}
	fmt.Fprintf(stderr, "step 3/%d move: %q\n", steps, cfg.Column)

	afterMove, err := b.Read(ctx, ref)
	if err != nil {
		return stepf(4, "read after move", err)
	}
	r.ColumnAfter = afterMove.Column
	fmt.Fprintf(stderr, "step 4/%d read: column %q, has_comment=%t\n", steps, afterMove.Column, afterMove.HasComment)
	if afterMove.Column != cfg.Column {
		return stepf(4, "read after move", fmt.Errorf("column is %q, want %q", afterMove.Column, cfg.Column))
	}

	if err := b.Comment(ctx, ref, commentBody(cfg), cfg.Marker); err != nil {
		return stepf(5, "comment", err)
	}
	fmt.Fprintf(stderr, "step 5/%d comment: marker %q\n", steps, cfg.Marker)

	afterComment, err := b.Read(ctx, ref)
	if err != nil {
		return stepf(6, "read after comment", err)
	}
	r.HasCommentAfter = afterComment.HasComment
	fmt.Fprintf(stderr, "step 6/%d read: column %q, has_comment=%t\n", steps, afterComment.Column, afterComment.HasComment)
	if !afterComment.HasComment {
		return stepf(6, "read after comment", fmt.Errorf("card reports no comment"))
	}

	restoreTo := cfg.RestoreColumn
	if restoreTo == "" {
		// A card with no Status value has nothing to return to; say so rather
		// than moving it to an empty column.
		restoreTo = before.Column
	}
	r.RestoredTo = restoreTo
	switch restoreTo {
	case "":
		fmt.Fprintf(stderr, "step 7/%d restore: the card had no column; leaving it in %q\n", steps, cfg.Column)
	case restoreNone:
		fmt.Fprintf(stderr, "step 7/%d restore: none; leaving the card in %q\n", steps, cfg.Column)
	default:
		if err := b.Move(ctx, ref, restoreTo); err != nil {
			return stepf(7, fmt.Sprintf("restore to %q", restoreTo), err)
		}
		fmt.Fprintf(stderr, "step 7/%d restore: %q\n", steps, restoreTo)
	}

	final, err := b.Read(ctx, ref)
	if err != nil {
		return stepf(7, "read after restore", err)
	}
	r.ColumnFinal = final.Column
	fmt.Fprintf(stderr, "step 7/%d read: final column %q\n", steps, final.Column)
	return nil
}

// resolveToken returns a static token or mints an installation token. Neither
// path prints the credential or any part of the private key.
func resolveToken(ctx context.Context, cfg settings, client *http.Client, stderr io.Writer) (string, error) {
	if cfg.Token != "" {
		if cfg.AppID != "" || cfg.InstallationID != "" || cfg.PrivateKeyFile != "" {
			fmt.Fprintln(stderr, "credentials: SMOKE_TOKEN is set, so the App fields are ignored")
		}
		fmt.Fprintln(stderr, "credentials: using SMOKE_TOKEN")
		return cfg.Token, nil
	}

	key, err := os.ReadFile(cfg.PrivateKeyFile)
	if err != nil {
		return "", fmt.Errorf("read SMOKE_PRIVATE_KEY_FILE: %w", err)
	}
	source := githubapp.New(cfg.APIURL, client)
	// The mint endpoint is the REST base, not /graphql, which is why both
	// derivations come from BOARD_API_URL.
	token, err := source.Token(ctx, githubapp.Credentials{
		AppID:          cfg.AppID,
		InstallationID: cfg.InstallationID,
		PrivateKey:     string(key),
	})
	if err != nil {
		return "", err
	}
	fmt.Fprintln(stderr, "credentials: minted an App installation token")
	return token, nil
}

// commentBody reads like a real handoff comment: a short heading, then the
// facts in code spans. The marker is in the first line, where the adapter's
// dedupe looks for it.
func commentBody(cfg settings) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Manual board smoke check `%s`.\n\n", cfg.Marker)
	fmt.Fprintf(&b, "- Card: `%s`\n", cfg.Item)
	fmt.Fprintf(&b, "- Project: `%s`\n", cfg.Project)
	fmt.Fprintf(&b, "- Moved to: `%s`\n", cfg.Column)
	return b.String()
}

// stepf names the step that failed, so a failure reads as an observation
// rather than a bare transport error.
func stepf(n int, action string, err error) error {
	return fmt.Errorf("step %d/%d %s: %w", n, steps, action, err)
}
