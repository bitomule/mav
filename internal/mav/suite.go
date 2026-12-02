package mav

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A suite is `mav run` given a folder (or several paths) instead of one flow,
// or any of the suite flags. Every selected flow runs as its own `mav run`
// child process -- the same isolation `--target` matrices use -- so a flow
// that hangs, crashes or leaves a simulator half-configured cannot corrupt
// the next one, and each keeps its own run directory and evidence.
//
// The suite itself only decides which flows run, in what order, whether a
// failure stops the rest, and how the outcome is reported (one compact line
// on stdout, suite.json in the suite directory, optionally JUnit XML).

var suiteValueFlags = map[string]bool{
	"--include-tags": true,
	"--exclude-tags": true,
	"--junit":        true,
}

var suiteBoolFlags = map[string]bool{
	"--continue-on-failure": true,
}

// suitePassthroughLimit caps the child output kept per flow in the JUnit
// report. The tail is kept: the failing line is last.
const suiteOutputLimit = 64 * 1024

type suiteArgs struct {
	Paths             []string
	IncludeTags       []string
	ExcludeTags       []string
	ContinueOnFailure bool
	JUnit             string
	Params            map[string]string
	ParamOrder        []string
	// Passthrough holds every other flag, verbatim, for each child.
	Passthrough []string
}

// isSuiteInvocation reports whether `mav run <args>` is a suite: a directory
// among the leading paths, several paths, or any suite flag.
func isSuiteInvocation(args []string) bool {
	paths, rest := splitSuitePaths(args)
	if len(paths) == 0 {
		return false
	}
	if len(paths) > 1 {
		return true
	}
	for _, arg := range rest {
		name := arg
		if i := strings.Index(arg, "="); i > 0 {
			name = arg[:i]
		}
		if suiteValueFlags[name] || suiteBoolFlags[name] {
			return true
		}
	}
	info, err := os.Stat(paths[0])
	return err == nil && info.IsDir()
}

func splitSuitePaths(args []string) (paths, rest []string) {
	i := 0
	for i < len(args) && !strings.HasPrefix(args[i], "-") {
		i++
	}
	return args[:i], args[i:]
}

func parseSuiteArgs(args []string) (suiteArgs, error) {
	parsed := suiteArgs{Params: map[string]string{}}
	paths, rest := splitSuitePaths(args)
	parsed.Paths = paths
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		name, inline, hasInline := arg, "", false
		if j := strings.Index(arg, "="); j > 0 && strings.HasPrefix(arg, "--") {
			name, inline, hasInline = arg[:j], arg[j+1:], true
		}
		takeValue := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			if i+1 >= len(rest) {
				return "", fmt.Errorf("flag_value_missing flag=%s", name)
			}
			i++
			return rest[i], nil
		}
		switch {
		case name == "--run":
			return parsed, fmt.Errorf("flag_unsupported flag=--run: a suite creates one run per flow")
		case name == "--include-tags" || name == "--exclude-tags":
			value, err := takeValue()
			if err != nil {
				return parsed, err
			}
			tags, err := splitTagList(value)
			if err != nil {
				return parsed, err
			}
			if name == "--include-tags" {
				parsed.IncludeTags = append(parsed.IncludeTags, tags...)
			} else {
				parsed.ExcludeTags = append(parsed.ExcludeTags, tags...)
			}
		case name == "--junit":
			value, err := takeValue()
			if err != nil {
				return parsed, err
			}
			if strings.TrimSpace(value) == "" {
				return parsed, fmt.Errorf("flag_value_missing flag=--junit")
			}
			parsed.JUnit = value
		case name == "--continue-on-failure" && !hasInline:
			parsed.ContinueOnFailure = true
		case name == "--param":
			value, err := takeValue()
			if err != nil {
				return parsed, fmt.Errorf("param_value_missing")
			}
			pair := strings.SplitN(value, "=", 2)
			if len(pair) != 2 || pair[0] == "" {
				return parsed, fmt.Errorf("param_invalid")
			}
			if _, seen := parsed.Params[pair[0]]; !seen {
				parsed.ParamOrder = append(parsed.ParamOrder, pair[0])
			}
			parsed.Params[pair[0]] = pair[1]
		default:
			parsed.Passthrough = append(parsed.Passthrough, arg)
		}
	}
	return parsed, nil
}

func splitTagList(value string) ([]string, error) {
	var tags []string
	for _, tag := range strings.Split(value, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			return nil, fmt.Errorf("tag_invalid: empty tag in %q", value)
		}
		tags = append(tags, tag)
	}
	return tags, nil
}

// normalizeFlowTags validates the `tags:` list at the top of a flow. A comma
// would be unaddressable from --include-tags, so it is refused rather than
// accepted and never matched.
func normalizeFlowTags(tags []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" || strings.ContainsAny(tag, ", \t\n") {
			return nil, fmt.Errorf("tag_invalid: %q must be non-empty and contain no commas or spaces", tag)
		}
		if !seen[tag] {
			seen[tag] = true
			out = append(out, tag)
		}
	}
	return out, nil
}

// suiteFlowSelected applies the tag filters. A flow runs when it carries any
// included tag (or none were requested) and none of the excluded ones;
// excluding wins over including.
func suiteFlowSelected(tags, include, exclude []string) bool {
	has := map[string]bool{}
	for _, tag := range tags {
		has[tag] = true
	}
	for _, tag := range exclude {
		if has[tag] {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	for _, tag := range include {
		if has[tag] {
			return true
		}
	}
	return false
}

type suiteEntry struct {
	Path string // as discovered, relative to the project root when inside it
	Abs  string
	Flow Flow
	// LoadErr is set when the file does not parse as a flow. It is reported
	// as an error instead of being skipped: tags are unreadable, so the
	// suite cannot prove the file was meant to be left out.
	LoadErr error
}

// discoverSuiteFlows expands paths into flow files. A directory contributes
// every .yaml/.yml below it in lexical order; hidden entries (.mav, .git) are
// skipped. Files named explicitly are always taken.
func discoverSuiteFlows(root string, paths []string) ([]suiteEntry, error) {
	var files []string
	seen := map[string]bool{}
	add := func(path string) error {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if !seen[abs] {
			seen[abs] = true
			files = append(files, abs)
		}
		return nil
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("suite_path_missing path=%s", path)
		}
		if !info.IsDir() {
			if err := add(path); err != nil {
				return nil, err
			}
			continue
		}
		var found []string
		err = filepath.WalkDir(path, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if p != path && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			switch strings.ToLower(filepath.Ext(d.Name())) {
			case ".yaml", ".yml":
				found = append(found, p)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		sort.Strings(found)
		for _, p := range found {
			if err := add(p); err != nil {
				return nil, err
			}
		}
	}
	entries := make([]suiteEntry, 0, len(files))
	for _, abs := range files {
		entry := suiteEntry{Abs: abs, Path: abs}
		if rel, err := filepath.Rel(root, abs); err == nil && !strings.HasPrefix(rel, "..") {
			entry.Path = rel
		}
		entry.Flow, entry.LoadErr = LoadFlow(abs)
		entries = append(entries, entry)
	}
	return entries, nil
}

type suiteResult struct {
	Path    string   `json:"file"`
	Name    string   `json:"name"`
	Tags    []string `json:"tags,omitempty"`
	Status  string   `json:"status"` // passed | failed | error | skipped
	Code    string   `json:"code,omitempty"`
	Message string   `json:"message,omitempty"`
	Run     string   `json:"run,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	Elapsed float64  `json:"seconds"`
	Output  string   `json:"-"`
}

type suiteManifest struct {
	ID       string        `json:"id"`
	Started  time.Time     `json:"started"`
	Seconds  float64       `json:"seconds"`
	Filtered int           `json:"filtered"`
	Results  []suiteResult `json:"results"`
}

func (c CLI) runSuite(ctx context.Context, opts GlobalOptions, args []string) error {
	parsed, err := parseSuiteArgs(args)
	if err != nil {
		return Fail("suite_args_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	entries, err := discoverSuiteFlows(c.Root, parsed.Paths)
	if err != nil {
		return Fail("suite_path_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	// A --param no flow declares is a typo, not a value for nobody: the same
	// refusal a single flow gives, once for the whole suite.
	for _, name := range parsed.ParamOrder {
		declared := false
		for _, entry := range entries {
			if _, ok := entry.Flow.Params[name]; ok {
				declared = true
			}
		}
		if !declared {
			return Fail("suite_args_invalid", map[string]string{"error": "param_unknown name=" + name}).Write(c.Stdout)
		}
	}

	var selected []suiteEntry
	filtered := 0
	for _, entry := range entries {
		if entry.LoadErr == nil && !suiteFlowSelected(entry.Flow.Tags, parsed.IncludeTags, parsed.ExcludeTags) {
			filtered++
			continue
		}
		selected = append(selected, entry)
	}

	base, err := newRunStateIn(filepath.Join(c.Root, MavDir, "runs"))
	if err != nil {
		return err
	}
	// The suite directory is not a run: keep it out of the run lookups that
	// look for a commands trail.
	_ = os.Remove(base.Commands)
	started := time.Now()
	results := make([]suiteResult, 0, len(selected))
	stopped := ""
	for index, entry := range selected {
		result := suiteResult{Path: entry.Path, Name: suiteFlowName(entry), Tags: entry.Flow.Tags}
		switch {
		case stopped != "":
			result.Status, result.Message = "skipped", stopped
		case ctx.Err() != nil:
			result.Status, result.Message = "skipped", "interrupted"
		case entry.LoadErr != nil:
			result.Status, result.Code, result.Message = "error", "flow_invalid", entry.LoadErr.Error()
			result.Output = "fail code=flow_invalid error=" + strconv.Quote(entry.LoadErr.Error())
		default:
			result = c.runSuiteFlow(ctx, opts, base, index, entry, parsed)
		}
		results = append(results, result)
		c.suiteProgress(index+1, len(selected), result)
		if (result.Status == "failed" || result.Status == "error") && !parsed.ContinueOnFailure && stopped == "" {
			stopped = "not run: " + result.Path + " failed and --continue-on-failure is not set"
		}
	}

	manifest := suiteManifest{ID: base.ID, Started: started, Seconds: roundSeconds(time.Since(started)), Filtered: filtered, Results: results}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	_ = os.WriteFile(filepath.Join(base.Dir, "suite.json"), data, 0o644)

	counts := map[string]int{}
	for _, result := range results {
		counts[result.Status]++
	}
	fields := map[string]string{
		"suite":   base.ID,
		"dir":     base.Dir,
		"total":   strconv.Itoa(len(results)),
		"passed":  strconv.Itoa(counts["passed"]),
		"failed":  strconv.Itoa(counts["failed"] + counts["error"]),
		"skipped": strconv.Itoa(counts["skipped"]),
		"elapsed": time.Since(started).Round(time.Millisecond).String(),
	}
	if len(parsed.IncludeTags)+len(parsed.ExcludeTags) > 0 {
		fields["filtered"] = strconv.Itoa(filtered)
	}
	if parsed.JUnit != "" {
		if err := writeJUnit(parsed.JUnit, manifest); err != nil {
			fields["error"] = err.Error()
			return Fail("junit_write_failed", fields).Write(c.Stdout)
		}
		fields["junit"] = parsed.JUnit
	}
	if len(results) == 0 {
		fields["next"] = "no flow matched; check the path and --include-tags/--exclude-tags"
		return Fail("suite_empty", fields).Write(c.Stdout)
	}
	if counts["failed"]+counts["error"] > 0 {
		return Fail("suite_failed", fields).Write(c.Stdout)
	}
	return c.OK("run", fields).Write(c.Stdout)
}

func (c CLI) suiteProgress(position, total int, result suiteResult) {
	if c.Stderr == nil {
		return
	}
	label := map[string]string{"passed": "PASS", "failed": "FAIL", "error": "ERROR", "skipped": "SKIP"}[result.Status]
	line := fmt.Sprintf("suite %d/%d %s %s %.1fs", position, total, label, result.Path, result.Elapsed)
	if result.Code != "" {
		line += " code=" + result.Code
	}
	fmt.Fprintln(c.Stderr, line)
}

func suiteFlowName(entry suiteEntry) string {
	if strings.TrimSpace(entry.Flow.Name) != "" {
		return entry.Flow.Name
	}
	return strings.TrimSuffix(filepath.Base(entry.Path), filepath.Ext(entry.Path))
}

var (
	suiteCodePattern  = regexp.MustCompile(`(?:^|\s)code=("(?:[^"\\]|\\.)*"|\S+)`)
	suiteRunPattern   = regexp.MustCompile(`(?:^|\s)run=("(?:[^"\\]|\\.)*"|\S+)`)
	suiteTitlePattern = regexp.MustCompile(`(?:^|\s)title=("(?:[^"\\]|\\.)*"|\S+)`)
	suiteDirPattern   = regexp.MustCompile(`(?:^|\s)dir=("(?:[^"\\]|\\.)*"|\S+)`)
)

func suiteField(pattern *regexp.Regexp, line string) string {
	match := pattern.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	value := match[1]
	if unquoted, err := strconv.Unquote(value); err == nil {
		return unquoted
	}
	return value
}

// runSuiteFlow runs one flow as `mav run <file>` in a child process and
// reduces the outcome to a result: passed only when the child exited 0 and
// printed no `fail` line.
func (c CLI) runSuiteFlow(ctx context.Context, opts GlobalOptions, base RunState, index int, entry suiteEntry, parsed suiteArgs) suiteResult {
	result := suiteResult{Path: entry.Path, Name: suiteFlowName(entry), Tags: entry.Flow.Tags}
	executable, err := os.Executable()
	if err != nil {
		result.Status, result.Code, result.Message = "error", "suite_exec_failed", err.Error()
		return result
	}
	var childArgs []string
	if opts.Verbose {
		childArgs = append(childArgs, "--verbose")
	}
	if opts.Raw {
		childArgs = append(childArgs, "--raw")
	}
	if opts.PreferDriver != "" {
		childArgs = append(childArgs, "--prefer-driver", opts.PreferDriver)
	}
	if opts.Profile != "" {
		childArgs = append(childArgs, "--profile", opts.Profile)
	}
	childArgs = append(childArgs, "run", entry.Abs)
	childArgs = append(childArgs, parsed.Passthrough...)
	for _, name := range parsed.ParamOrder {
		if _, ok := entry.Flow.Params[name]; ok {
			childArgs = append(childArgs, "--param", name+"="+parsed.Params[name])
		}
	}

	started := time.Now()
	cmd := exec.CommandContext(ctx, executable, childArgs...)
	cmd.Dir = c.Root
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	runErr := cmd.Run()
	result.Elapsed = roundSeconds(time.Since(started))
	text := strings.TrimSpace(output.String())
	if len(text) > suiteOutputLimit {
		text = "...[truncated]\n" + text[len(text)-suiteOutputLimit:]
	}
	result.Output = text

	failLine := ""
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "fail ") {
			failLine = strings.TrimSpace(line)
		}
	}
	// The last ok/fail line names the run directory in both outcomes.
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ok ") || strings.HasPrefix(line, "fail ") {
			if run := suiteField(suiteRunPattern, line); run != "" {
				result.Run = run
			}
			if dir := suiteField(suiteDirPattern, line); dir != "" {
				result.Dir = dir
			}
		}
	}
	switch {
	case failLine != "":
		result.Status = "failed"
		result.Code = suiteField(suiteCodePattern, failLine)
		result.Message = "flow failed: " + result.Code
		if title := suiteField(suiteTitlePattern, failLine); title != "" {
			result.Message += " (" + title + ")"
		}
	case runErr != nil:
		result.Status = "failed"
		result.Code = "exit_status"
		result.Message = runErr.Error()
		if ctx.Err() != nil {
			result.Status, result.Code, result.Message = "skipped", "", "interrupted"
		}
	default:
		result.Status = "passed"
	}
	return result
}

func roundSeconds(d time.Duration) float64 {
	return float64(d.Round(time.Millisecond)) / float64(time.Second)
}

// JUnit XML. The shape is the common denominator CI parsers accept
// (Jenkins, GitLab, GitHub test reporters, CircleCI, Bitrise): a
// <testsuites> root holding one <testsuite> of <testcase> elements, with
// <failure>, <error> or <skipped> as the only child that marks a status and
// the child output in <system-out>.

type junitSuites struct {
	XMLName  xml.Name     `xml:"testsuites"`
	Name     string       `xml:"name,attr"`
	Tests    int          `xml:"tests,attr"`
	Failures int          `xml:"failures,attr"`
	Errors   int          `xml:"errors,attr"`
	Skipped  int          `xml:"skipped,attr"`
	Time     string       `xml:"time,attr"`
	Suite    []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name      string      `xml:"name,attr"`
	Tests     int         `xml:"tests,attr"`
	Failures  int         `xml:"failures,attr"`
	Errors    int         `xml:"errors,attr"`
	Skipped   int         `xml:"skipped,attr"`
	Time      string      `xml:"time,attr"`
	Timestamp string      `xml:"timestamp,attr"`
	Cases     []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name      string        `xml:"name,attr"`
	Classname string        `xml:"classname,attr"`
	File      string        `xml:"file,attr,omitempty"`
	Time      string        `xml:"time,attr"`
	Props     *junitProps   `xml:"properties,omitempty"`
	Failure   *junitProblem `xml:"failure,omitempty"`
	Error     *junitProblem `xml:"error,omitempty"`
	Skipped   *junitSkipped `xml:"skipped,omitempty"`
	SystemOut string        `xml:"system-out,omitempty"`
}

type junitProps struct {
	Items []junitProp `xml:"property"`
}

type junitProp struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type junitProblem struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Text    string `xml:",chardata"`
}

type junitSkipped struct {
	Message string `xml:"message,attr,omitempty"`
}

func junitClassname(path string) string {
	path = filepath.ToSlash(strings.TrimSuffix(path, filepath.Ext(path)))
	path = strings.TrimPrefix(path, "./")
	return strings.ReplaceAll(strings.Trim(path, "/"), "/", ".")
}

func buildJUnit(manifest suiteManifest) junitSuites {
	suite := junitSuite{
		Name:      "mav",
		Timestamp: manifest.Started.UTC().Format("2006-01-02T15:04:05"),
		Time:      strconv.FormatFloat(manifest.Seconds, 'f', 3, 64),
	}
	for _, result := range manifest.Results {
		tc := junitCase{
			Name:      result.Name,
			Classname: junitClassname(result.Path),
			File:      filepath.ToSlash(result.Path),
			Time:      strconv.FormatFloat(result.Elapsed, 'f', 3, 64),
		}
		// A failure carries the output in its own body; repeating it in
		// system-out makes every CI viewer show it twice.
		if result.Status == "passed" {
			tc.SystemOut = result.Output
		}
		var props []junitProp
		if len(result.Tags) > 0 {
			props = append(props, junitProp{Name: "tags", Value: strings.Join(result.Tags, ",")})
		}
		if result.Run != "" {
			props = append(props, junitProp{Name: "run", Value: result.Run})
		}
		if len(props) > 0 {
			tc.Props = &junitProps{Items: props}
		}
		kind := result.Code
		if kind == "" {
			kind = "flow_failed"
		}
		switch result.Status {
		case "failed":
			tc.Failure = &junitProblem{Message: result.Message, Type: kind, Text: result.Output}
			suite.Failures++
		case "error":
			tc.Error = &junitProblem{Message: result.Message, Type: kind, Text: result.Output}
			suite.Errors++
		case "skipped":
			tc.Skipped = &junitSkipped{Message: result.Message}
			suite.Skipped++
		}
		suite.Cases = append(suite.Cases, tc)
	}
	suite.Tests = len(suite.Cases)
	return junitSuites{
		Name: "mav", Tests: suite.Tests, Failures: suite.Failures, Errors: suite.Errors,
		Skipped: suite.Skipped, Time: suite.Time, Suite: []junitSuite{suite},
	}
}

func writeJUnit(path string, manifest suiteManifest) error {
	data, err := xml.MarshalIndent(buildJUnit(manifest), "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, append([]byte(xml.Header), append(data, '\n')...), 0o644)
}
