package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// --- Jira JSON types ---

type jiraSearchResult struct {
	Key    string `json:"key"`
	Fields struct {
		Summary   string `json:"summary"`
		Status    struct {
			Name           string `json:"name"`
			StatusCategory struct {
				Key string `json:"key"`
			} `json:"statusCategory"`
		} `json:"status"`
		IssueType struct {
			Subtask bool `json:"subtask"`
		} `json:"issuetype"`
	} `json:"fields"`
}

type jiraViewResult struct {
	Fields struct {
		Parent *struct {
			Key string `json:"key"`
		} `json:"parent"`
	} `json:"fields"`
}

// --- Domain types ---

// Issue represents a Jira issue fetched from the active sprint.
type Issue struct {
	Key               string
	Summary           string
	StatusCategoryKey string
	IsSubtask         bool
	ParentKey         string
}

// PattoEntry represents an existing task entry found in a .pn file.
type PattoEntry struct {
	Key         string
	LineIdx     int
	PattoStatus string
}

// Config holds the runtime configuration parsed from CLI flags.
type Config struct {
	Site        string
	Project     string
	JQL         string
	File        string
	AcliPath    string
	DryRun      bool
	KeyPattern  *regexp.Regexp
}

// syncResult tracks what the sync operation did.
type syncResult struct {
	updated  []string
	appended []string
	skipped  []string
}

// Jira status category key -> patto task status
var statusMap = map[string]string{
	"new":           "todo",
	"indeterminate": "doing",
	"done":          "done",
}

var (
	reTaskStatus  = regexp.MustCompile(`\{@task\s+([^}]*)\}`)
	reStatusField = regexp.MustCompile(`status=(\S+)`)
)

// --- acli runner ---

func runAcli(cfg *Config, args ...string) ([]byte, error) {
	cmd := exec.Command(cfg.AcliPath, append([]string{"jira"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("acli %s: %s", strings.Join(args, " "), string(ee.Stderr))
		}
		return nil, fmt.Errorf("acli %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// --- Jira fetching ---

func fetchSprintIssues(cfg *Config) ([]Issue, error) {
	out, err := runAcli(cfg, "workitem", "search", "--jql", cfg.JQL, "--fields", "key,summary,status,issuetype", "--json")
	if err != nil {
		return nil, err
	}

	var results []jiraSearchResult
	if err := json.Unmarshal(out, &results); err != nil {
		return nil, fmt.Errorf("parse search results: %w", err)
	}

	issues := make([]Issue, 0, len(results))
	for _, r := range results {
		issues = append(issues, Issue{
			Key:               r.Key,
			Summary:           r.Fields.Summary,
			StatusCategoryKey: r.Fields.Status.StatusCategory.Key,
			IsSubtask:         r.Fields.IssueType.Subtask,
		})
	}
	return issues, nil
}

func fetchParentKey(cfg *Config, issueKey string) (string, error) {
	out, err := runAcli(cfg, "workitem", "view", issueKey, "--fields", "*all", "--json")
	if err != nil {
		return "", err
	}

	var result jiraViewResult
	if err := json.Unmarshal(out, &result); err != nil {
		return "", fmt.Errorf("parse view result for %s: %w", issueKey, err)
	}
	if result.Fields.Parent != nil {
		return result.Fields.Parent.Key, nil
	}
	return "", nil
}

func resolveParents(cfg *Config, issues []Issue) error {
	for i := range issues {
		if !issues[i].IsSubtask {
			continue
		}
		key, err := fetchParentKey(cfg, issues[i].Key)
		if err != nil {
			return err
		}
		issues[i].ParentKey = key
	}
	return nil
}

// --- Patto formatting ---

func jiraURL(site, key string) string {
	return fmt.Sprintf("https://%s/browse/%s", site, key)
}

func pattoStatusFromJira(categoryKey string) string {
	if s, ok := statusMap[categoryKey]; ok {
		return s
	}
	return "todo"
}

func formatPattoLine(cfg *Config, issue Issue, indent string) string {
	status := pattoStatusFromJira(issue.StatusCategoryKey)
	url := jiraURL(cfg.Site, issue.Key)
	return fmt.Sprintf("%s[%s %s %s] {@task status=%s} #%s",
		indent, issue.Key, issue.Summary, url, status, issue.Key)
}

// --- Patto file parsing ---

func parseExistingEntries(lines []string, keyPattern *regexp.Regexp) map[string]PattoEntry {
	entries := make(map[string]PattoEntry)
	for idx, line := range lines {
		m := keyPattern.FindString(line)
		if m == "" {
			continue
		}
		var pattoStatus string
		if tm := reTaskStatus.FindStringSubmatch(line); len(tm) > 1 {
			if sm := reStatusField.FindStringSubmatch(tm[1]); len(sm) > 1 {
				pattoStatus = sm[1]
			}
		}
		entries[m] = PattoEntry{
			Key:         m,
			LineIdx:     idx,
			PattoStatus: pattoStatus,
		}
	}
	return entries
}

func updateStatusInLine(line, newStatus string) string {
	return reTaskStatus.ReplaceAllStringFunc(line, func(match string) string {
		inner := reTaskStatus.FindStringSubmatch(match)
		if len(inner) < 2 {
			return match
		}
		replaced := reStatusField.ReplaceAllString(inner[1], "status="+newStatus)
		return "{@task " + replaced + "}"
	})
}

// --- Sync logic ---

func doSync(cfg *Config) error {
	pattoPath, _ := filepath.Abs(cfg.File)

	fmt.Printf("Fetching sprint issues (JQL: %s)...\n", cfg.JQL)
	issues, err := fetchSprintIssues(cfg)
	if err != nil {
		return err
	}
	if len(issues) == 0 {
		fmt.Println("No issues found.")
		return nil
	}

	fmt.Printf("Found %d issues. Resolving parent/subtask relationships...\n", len(issues))
	if err := resolveParents(cfg, issues); err != nil {
		return err
	}

	// Read existing file
	lines, err := readLines(pattoPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", pattoPath, err)
	}

	existing := parseExistingEntries(lines, cfg.KeyPattern)
	var result syncResult

	// Phase 1: Update status of existing entries
	for _, issue := range issues {
		entry, found := existing[issue.Key]
		if !found {
			continue
		}
		newStatus := pattoStatusFromJira(issue.StatusCategoryKey)

		if entry.PattoStatus == "paused" {
			result.skipped = append(result.skipped, fmt.Sprintf("%s (status=paused, kept)", issue.Key))
			continue
		}
		if entry.PattoStatus != newStatus {
			lines[entry.LineIdx] = updateStatusInLine(lines[entry.LineIdx], newStatus)
			result.updated = append(result.updated, fmt.Sprintf("%s: %s -> %s", issue.Key, entry.PattoStatus, newStatus))
		} else {
			result.skipped = append(result.skipped, fmt.Sprintf("%s (unchanged)", issue.Key))
		}
	}

	// Phase 2: Insert new entries
	var newIssues []Issue
	for _, issue := range issues {
		if _, found := existing[issue.Key]; !found {
			newIssues = append(newIssues, issue)
		}
	}

	if len(newIssues) > 0 {
		topLevel := filterIssues(newIssues, func(i Issue) bool { return !i.IsSubtask })
		subtasks := filterIssues(newIssues, func(i Issue) bool { return i.IsSubtask })

		topLevelKeys := make(map[string]bool)
		for _, i := range topLevel {
			topLevelKeys[i.Key] = true
		}

		// Group subtasks by parent
		subtasksByParent := make(map[string][]Issue)
		var orphanSubtasks []Issue
		for _, st := range subtasks {
			if st.ParentKey != "" {
				subtasksByParent[st.ParentKey] = append(subtasksByParent[st.ParentKey], st)
			} else {
				orphanSubtasks = append(orphanSubtasks, st)
			}
		}

		// Separate subtasks whose parent already exists in the file
		subtasksForExisting := make(map[string][]Issue)
		for parentKey, children := range subtasksByParent {
			if _, inFile := existing[parentKey]; inFile && !topLevelKeys[parentKey] {
				subtasksForExisting[parentKey] = children
				delete(subtasksByParent, parentKey)
			}
		}

		// Build lines to prepend at the head
		var headLines []string
		for _, issue := range topLevel {
			headLines = append(headLines, formatPattoLine(cfg, issue, ""))
			result.appended = append(result.appended, issue.Key)

			if children, ok := subtasksByParent[issue.Key]; ok {
				for _, child := range children {
					headLines = append(headLines, formatPattoLine(cfg, child, "\t"))
					result.appended = append(result.appended, fmt.Sprintf("\t%s (under %s)", child.Key, issue.Key))
				}
				delete(subtasksByParent, issue.Key)
			}
		}

		// Remaining orphan subtasks
		for _, children := range subtasksByParent {
			for _, child := range children {
				headLines = append(headLines, formatPattoLine(cfg, child, ""))
				result.appended = append(result.appended, fmt.Sprintf("%s (orphan subtask)", child.Key))
			}
		}
		for _, child := range orphanSubtasks {
			headLines = append(headLines, formatPattoLine(cfg, child, ""))
			result.appended = append(result.appended, fmt.Sprintf("%s (orphan subtask)", child.Key))
		}

		// Prepend to file
		if len(headLines) > 0 {
			lines = append(headLines, lines...)
		}

		// Insert subtasks under their existing parent (re-parse after prepend shifted indices)
		existing = parseExistingEntries(lines, cfg.KeyPattern)
		for parentKey, children := range subtasksForExisting {
			entry, ok := existing[parentKey]
			if !ok {
				continue
			}
			insertIdx := entry.LineIdx + 1
			for i, child := range children {
				newLine := formatPattoLine(cfg, child, "\t")
				lines = slices.Insert(lines, insertIdx+i, newLine)
				result.appended = append(result.appended, fmt.Sprintf("\t%s (under %s)", child.Key, parentKey))
			}
		}
	}

	// Summary
	printSummary(result)
	if len(result.updated) == 0 && len(result.appended) == 0 {
		return nil
	}

	if cfg.DryRun {
		fmt.Println("\n[DRY RUN] No changes written.")
		fmt.Println("\nWould write:")
		fmt.Println(strings.Join(lines, "\n"))
	} else {
		if err := writeLines(pattoPath, lines); err != nil {
			return fmt.Errorf("write %s: %w", pattoPath, err)
		}
		fmt.Printf("\nWrote %s\n", pattoPath)
	}
	return nil
}

func printSummary(r syncResult) {
	fmt.Println("\n--- Sync Summary ---")
	if len(r.updated) > 0 {
		fmt.Printf("Updated (%d):\n", len(r.updated))
		for _, u := range r.updated {
			fmt.Printf("  %s\n", u)
		}
	}
	if len(r.appended) > 0 {
		fmt.Printf("Appended (%d):\n", len(r.appended))
		for _, a := range r.appended {
			fmt.Printf("  %s\n", a)
		}
	}
	if len(r.skipped) > 0 {
		fmt.Printf("Skipped (%d):\n", len(r.skipped))
		for _, s := range r.skipped {
			fmt.Printf("  %s\n", s)
		}
	}
	if len(r.updated) == 0 && len(r.appended) == 0 {
		fmt.Println("Nothing to do. File is up to date.")
	}
}

// --- File I/O ---

func readLines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	content := string(data)
	if content == "" {
		return nil, nil
	}
	return strings.Split(strings.TrimRight(content, "\n"), "\n"), nil
}

func writeLines(path string, lines []string) error {
	content := strings.Join(lines, "\n") + "\n"
	return os.WriteFile(path, []byte(content), 0644)
}

// --- Helpers ---

func filterIssues(issues []Issue, pred func(Issue) bool) []Issue {
	var out []Issue
	for _, i := range issues {
		if pred(i) {
			out = append(out, i)
		}
	}
	return out
}

// --- CLI ---

const usage = `patto-jira-sync - Sync Jira sprint tasks into a patto (.pn) note file.

Usage:
  patto-jira-sync [flags] <file.pn>

Flags:
  --site <host>       Jira site hostname (e.g. myteam.atlassian.net)  [required]
  --project <key>     Jira project key (e.g. PROJ)                    [required]
  --jql <query>       Custom JQL query (overrides default sprint query)
  --acli <path>       Path to acli binary (default: "acli" from PATH)
  --dry-run           Show what would change without writing the file
  -h, --help          Show this help

Examples:
  # Sync active sprint tasks for project PROJ
  patto-jira-sync --site myteam.atlassian.net --project PROJ tasks.pn

  # Use a specific acli binary (e.g. installed via mise)
  patto-jira-sync --acli ~/.local/share/mise/shims/acli \
    --site myteam.atlassian.net --project PROJ tasks.pn

  # Dry run with custom JQL
  patto-jira-sync --site myteam.atlassian.net --project PROJ \
    --jql "project = PROJ AND status = 'In Progress'" --dry-run tasks.pn

The tool requires 'acli' (Atlassian CLI) to be installed and authenticated.
Run 'acli jira auth login --web' to authenticate.
`

func parseArgs(args []string) (*Config, error) {
	cfg := &Config{}
	var positional []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Print(usage)
			os.Exit(0)
		case "--dry-run":
			cfg.DryRun = true
		case "--site":
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("--site requires a value")
			}
			cfg.Site = args[i]
		case "--project":
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("--project requires a value")
			}
			cfg.Project = args[i]
		case "--jql":
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("--jql requires a value")
			}
			cfg.JQL = args[i]
		case "--acli":
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("--acli requires a value")
			}
			cfg.AcliPath = args[i]
		default:
			if strings.HasPrefix(args[i], "-") {
				return nil, fmt.Errorf("unknown flag: %s", args[i])
			}
			positional = append(positional, args[i])
		}
	}

	if cfg.Site == "" {
		return nil, fmt.Errorf("--site is required")
	}
	if cfg.Project == "" {
		return nil, fmt.Errorf("--project is required")
	}
	if len(positional) == 0 {
		return nil, fmt.Errorf("target .pn file is required as a positional argument")
	}
	if len(positional) > 1 {
		return nil, fmt.Errorf("only one target file is allowed, got: %s", strings.Join(positional, ", "))
	}
	cfg.File = positional[0]

	if cfg.JQL == "" {
		cfg.JQL = fmt.Sprintf("project = %s AND assignee = currentUser() AND sprint in openSprints()", cfg.Project)
	}

	cfg.KeyPattern = regexp.MustCompile(`\b` + regexp.QuoteMeta(cfg.Project) + `-\d+\b`)

	if cfg.AcliPath == "" {
		cfg.AcliPath = "acli"
	}

	return cfg, nil
}

func main() {
	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\nRun 'patto-jira-sync --help' for usage.\n", err)
		os.Exit(2)
	}

	if err := doSync(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
