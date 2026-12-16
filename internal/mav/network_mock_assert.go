package mav

import (
	"bufio"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// network.mock.assert checks the mock's request log (network-mock.jsonl)
// for a request, so a flow can say the app made it, or did not, without an
// exec step reading the file and without inferring it from a transient UI.
//
// Matching, for each request line the addon wrote:
//   - url: a path ("/api/items?id=1") or a full URL ("https://host/api/items").
//     The path must equal the request's path. A full URL also requires the
//     same scheme and host. Each query parameter given must be in the
//     request: `k=v` needs exactly the value v, `k=` needs an empty value,
//     and a bare `k` accepts any value. Parameters the request has and the
//     url does not name are ignored.
//   - urlRegex: a Go regular expression searched (not anchored) in the full
//     request URL as logged. Takes the place of url.
//   - method: optional, compared without case.
//
// served: true passes when a matching request was answered by the mock
// (replayed in replay mode, recorded in record mode). served: false passes
// when no matching request is in the log at all, answered or not.

const (
	networkMockAssertDefaultTimeout = 5 * time.Second
	networkMockAssertPoll           = 100 * time.Millisecond
	networkMockAssertListed         = 5
)

type networkMockQueryRule struct {
	Key      string
	Value    string
	AnyValue bool
}

type networkMockRequestMatcher struct {
	Scheme string
	Host   string
	Path   string
	Query  []networkMockQueryRule
	Regex  *regexp.Regexp
	Method string
}

type networkMockRequest struct {
	Type   string
	Method string
	URL    string
	Status int
}

func (r networkMockRequest) String() string {
	return r.Method + " " + r.URL + " (" + r.Type + ")"
}

// served says whether the mock answered the request itself.
func (r networkMockRequest) served() bool {
	switch r.Type {
	case "replayed":
		return true
	case "recorded":
		return r.Status > 0
	}
	return false
}

type networkMockAssertSpec struct {
	Matcher networkMockRequestMatcher
	Served  bool
	Timeout time.Duration
}

// networkMockAssertProblem is a step that cannot run as written; lint and
// the run report it with the same code.
type networkMockAssertProblem struct {
	Code    string
	Message string
}

func parseNetworkMockAssert(params map[string]string) (networkMockAssertSpec, *networkMockAssertProblem) {
	spec := networkMockAssertSpec{Served: true}
	rawURL := strings.TrimSpace(params["url"])
	rawRegex := strings.TrimSpace(params["urlRegex"])
	switch {
	case rawURL == "" && rawRegex == "":
		return spec, &networkMockAssertProblem{"network_mock_assert_url_missing", "network.mock.assert needs url or urlRegex"}
	case rawURL != "" && rawRegex != "":
		return spec, &networkMockAssertProblem{"network_mock_assert_url_conflict", "network.mock.assert takes url or urlRegex, not both"}
	case rawURL != "":
		matcher, problem := parseNetworkMockURLRule(rawURL)
		if problem != nil {
			return spec, problem
		}
		spec.Matcher = matcher
	default:
		re, err := regexp.Compile(rawRegex)
		if err != nil {
			return spec, &networkMockAssertProblem{"network_mock_assert_url_invalid", "urlRegex is not a valid regular expression: " + err.Error()}
		}
		spec.Matcher.Regex = re
	}
	spec.Matcher.Method = strings.TrimSpace(params["method"])
	switch strings.ToLower(strings.TrimSpace(params["served"])) {
	case "", "true":
	case "false":
		spec.Served = false
	default:
		return spec, &networkMockAssertProblem{"network_mock_assert_served_invalid", "served must be true or false"}
	}
	if spec.Served {
		spec.Timeout = networkMockAssertDefaultTimeout
	}
	if raw := strings.TrimSpace(params["timeout"]); raw != "" {
		timeout, err := time.ParseDuration(raw)
		if err != nil || timeout < 0 {
			return spec, &networkMockAssertProblem{"timeout_invalid", "timeout must be a valid duration"}
		}
		spec.Timeout = timeout
	}
	return spec, nil
}

func parseNetworkMockURLRule(raw string) (networkMockRequestMatcher, *networkMockAssertProblem) {
	invalid := &networkMockAssertProblem{"network_mock_assert_url_invalid", "url must be a path starting with / or a full URL with scheme and host"}
	parsed, err := url.Parse(raw)
	if err != nil {
		return networkMockRequestMatcher{}, invalid
	}
	matcher := networkMockRequestMatcher{Path: normalizeMockPath(parsed.Path)}
	if parsed.Scheme != "" || parsed.Host != "" {
		if parsed.Scheme == "" || parsed.Host == "" {
			return networkMockRequestMatcher{}, invalid
		}
		matcher.Scheme = strings.ToLower(parsed.Scheme)
		matcher.Host = strings.ToLower(parsed.Host)
	} else if !strings.HasPrefix(raw, "/") {
		return networkMockRequestMatcher{}, invalid
	}
	for _, part := range strings.Split(parsed.RawQuery, "&") {
		if part == "" {
			continue
		}
		key, value, hasValue := strings.Cut(part, "=")
		key, keyErr := url.QueryUnescape(key)
		value, valueErr := url.QueryUnescape(value)
		if keyErr != nil || valueErr != nil {
			return networkMockRequestMatcher{}, &networkMockAssertProblem{"network_mock_assert_url_invalid", "url has a query parameter that is not valid URL encoding: " + part}
		}
		matcher.Query = append(matcher.Query, networkMockQueryRule{Key: key, Value: value, AnyValue: !hasValue})
	}
	return matcher, nil
}

func normalizeMockPath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// matchesURL is the url or urlRegex rule alone, without the method.
func (m networkMockRequestMatcher) matchesURL(rawURL string) bool {
	if m.Regex != nil {
		return m.Regex.MatchString(rawURL)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if m.Scheme != "" && (strings.ToLower(parsed.Scheme) != m.Scheme || strings.ToLower(parsed.Host) != m.Host) {
		return false
	}
	if normalizeMockPath(parsed.Path) != m.Path {
		return false
	}
	query, _ := url.ParseQuery(parsed.RawQuery)
	for _, rule := range m.Query {
		values, ok := query[rule.Key]
		if !ok {
			return false
		}
		if rule.AnyValue {
			continue
		}
		found := false
		for _, value := range values {
			if value == rule.Value {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (m networkMockRequestMatcher) matches(request networkMockRequest) bool {
	if m.Method != "" && !strings.EqualFold(m.Method, request.Method) {
		return false
	}
	return m.matchesURL(request.URL)
}

// samePath is what a failure lists when nothing matched: requests to the
// same path, whose query or method differ.
func (m networkMockRequestMatcher) samePath(request networkMockRequest) bool {
	if m.Regex != nil {
		return false
	}
	parsed, err := url.Parse(request.URL)
	return err == nil && normalizeMockPath(parsed.Path) == m.Path
}

// readNetworkMockRequests is every request line of the mock's log.
func readNetworkMockRequests(path string) []networkMockRequest {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	var requests []networkMockRequest
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var event struct {
			Event  string `json:"event"`
			Type   string `json:"type"`
			Method string `json:"method"`
			URL    string `json:"url"`
			Status *int   `json:"status"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Event != "request" {
			continue
		}
		request := networkMockRequest{Type: event.Type, Method: event.Method, URL: event.URL}
		if event.Status != nil {
			request.Status = *event.Status
		}
		requests = append(requests, request)
	}
	return requests
}

type networkMockAssertOutcome struct {
	Passed   bool
	Requests int
	Served   []networkMockRequest
	Matched  []networkMockRequest
	SamePath []networkMockRequest
}

func evaluateNetworkMockAssert(spec networkMockAssertSpec, requests []networkMockRequest) networkMockAssertOutcome {
	outcome := networkMockAssertOutcome{Requests: len(requests)}
	for _, request := range requests {
		if spec.Matcher.matches(request) {
			outcome.Matched = append(outcome.Matched, request)
			if request.served() {
				outcome.Served = append(outcome.Served, request)
			}
		} else if spec.Matcher.samePath(request) {
			outcome.SamePath = append(outcome.SamePath, request)
		}
	}
	if spec.Served {
		outcome.Passed = len(outcome.Served) > 0
	} else {
		outcome.Passed = len(outcome.Matched) == 0
	}
	return outcome
}

func listNetworkMockRequests(requests []networkMockRequest) string {
	listed := make([]string, 0, networkMockAssertListed)
	for i, request := range requests {
		if i == networkMockAssertListed {
			break
		}
		listed = append(listed, request.String())
	}
	return strings.Join(listed, "; ")
}

// assertNetworkMock runs the network.mock.assert step. served: true polls
// the log until a match appears or the timeout passes; served: false fails
// as soon as a match appears, and passes once the timeout (none by
// default) passes without one.
func (c CLI) assertNetworkMock(ctx context.Context, run RunState, params map[string]string) (map[string]string, error) {
	fields := copyParams(params)
	state, ok := loadNetworkMockState(run)
	if !ok {
		fields["next"] = "start a mock with network.mock before asserting on its requests"
		return mockErr(fields, "network_mock_assert_without_mock")
	}
	spec, problem := parseNetworkMockAssert(params)
	if problem != nil {
		fields["next"] = problem.Message
		return mockErr(fields, problem.Code)
	}
	events := state.Events
	if events == "" {
		events = filepath.Join(run.Dir, "network-mock.jsonl")
	}
	fields["served"] = strconv.FormatBool(spec.Served)
	deadline := time.Now().Add(spec.Timeout)
	for {
		outcome := evaluateNetworkMockAssert(spec, readNetworkMockRequests(events))
		// A served: true step can pass early; a served: false step can only
		// fail early.
		earlyAnswer := (spec.Served && outcome.Passed) || (!spec.Served && !outcome.Passed)
		if earlyAnswer || !time.Now().Before(deadline) {
			fields["requests"] = strconv.Itoa(outcome.Requests)
			fields["matched"] = strconv.Itoa(len(outcome.Matched))
			if outcome.Passed {
				if spec.Served {
					fields["request"] = outcome.Served[0].String()
				}
				return fields, nil
			}
			fields["events"] = events
			if len(outcome.Matched) > 0 {
				fields["seen"] = listNetworkMockRequests(outcome.Matched)
			} else if len(outcome.SamePath) > 0 {
				fields["same_path"] = listNetworkMockRequests(outcome.SamePath)
			}
			if spec.Served {
				if len(outcome.Matched) > 0 {
					fields["next"] = "the app made the request but the mock did not answer it (unmatched or ignored host); record it again or check hosts/ignoreHosts"
				} else {
					fields["next"] = "no matching request in the mock log within " + spec.Timeout.String() + "; check url, method and the query values, or raise timeout"
				}
			} else {
				fields["next"] = "the app made a request the flow says it must not make"
			}
			return mockErr(fields, "network_mock_assert_failed")
		}
		timer := time.NewTimer(networkMockAssertPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fields, ctx.Err()
		case <-timer.C:
		}
	}
}

// lintNetworkMockAssertStep checks a network.mock.assert step with the
// parser the run uses. A step whose values come from bindings is left to
// the run.
func lintNetworkMockAssertStep(step FlowStep, add func(severity, code, message string)) {
	if step.Action != "network.mock.assert" {
		return
	}
	for _, key := range []string{"url", "urlRegex", "method", "served", "timeout"} {
		if isFlowBinding(step.Params[key]) {
			return
		}
	}
	if _, problem := parseNetworkMockAssert(step.Params); problem != nil {
		add("error", problem.Code, problem.Message)
	}
}
