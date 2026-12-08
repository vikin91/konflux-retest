package konfluxretest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const redHatKonfluxAppID = 296509

type (
	checkApp struct {
		ID int64 `json:"id"`
	}
	githubClient struct {
		verifyIdentity          bool
		verifyMissingPRTriggers bool
		verifyCommentTriggers   bool
		identity                func(context.Context, checkRun, string, string, string, int) (runObservation, error)
		baseURL                 string
		token                   string
		http                    *http.Client
	}
	githubStatusError int
	pullRequest       struct {
		ID     int64  `json:"id"`
		Number int    `json:"number"`
		State  string `json:"state"`
		Head   struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	checkRun struct {
		identityKnown         bool
		githubSuccess         bool
		imageURL, imageDigest string
		ID                    int64     `json:"id"`
		HeadSHA               string    `json:"head_sha"`
		DetailsURL            string    `json:"details_url"`
		ExternalID            string    `json:"external_id"`
		StartedAt             time.Time `json:"started_at"`
		Name                  string    `json:"name"`
		Status                string    `json:"status"`
		Conclusion            string    `json:"conclusion"`
		Output                struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
			Text    string `json:"text"`
		} `json:"output"`
		App                 checkApp      `json:"app"`
		PullRequests        []pullRequest `json:"pull_requests"`
		startFailure        *StartFailure
		retryPRStartFailure bool
	}
)

func (status githubStatusError) Error() string {
	return fmt.Sprintf("GitHub API returned HTTP %d (%s); check token access and API rate limits", status, http.StatusText(int(status)))
}

// file reads pinned source, including fork-specific pipeline parameters.
func (c githubClient) file(ctx context.Context, repo, sha, path string) ([]byte, error) {
	var response struct {
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	if err := c.get(ctx, fmt.Sprintf("/repos/%s/contents/%s?ref=%s", repo, strings.Join(parts, "/"), url.QueryEscape(sha)), &response); err != nil {
		return nil, fmt.Errorf("read %s at commit %s: %w", path, sha, err)
	}
	if response.Encoding != "base64" {
		return nil, fmt.Errorf("unsupported GitHub content encoding for %s", path)
	}
	data, err := base64.StdEncoding.DecodeString(response.Content)
	if err != nil {
		return nil, fmt.Errorf("could not decode %s", path)
	}
	return data, nil
}

func (c githubClient) get(ctx context.Context, path string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") ||
		req.URL.Hostname() == "" || req.URL.User != nil || strings.ContainsAny(c.baseURL, "?#") {
		return errors.New("invalid GitHub request URL")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "konflux-retest")
	resp, err := c.http.Do(req)
	if err != nil {
		return networkDiagnostic("GitHub API request failed", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Do not echo arbitrary response bodies, which can contain credentials or terminal controls.
		kind := checkStatusKind(resp.StatusCode)
		if resp.StatusCode == http.StatusForbidden && githubRateLimited(resp) {
			kind = ErrCheckRateLimit
		}
		return classify(kind, githubStatusError(resp.StatusCode))
	}
	if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
		if isNetworkError(err) {
			return networkDiagnostic("could not decode GitHub response", err)
		}
		return diagnosticError("could not decode GitHub response", err)
	}
	return nil
}

// githubRateLimited checks the body for secondary limits without a retry header.
func githubRateLimited(resp *http.Response) bool {
	if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
		return true
	}
	var detail struct{ Message string }
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&detail) == nil &&
		strings.Contains(strings.ToLower(detail.Message), "secondary rate limit")
}

func (c githubClient) checks(ctx context.Context, repo, sha string) ([]checkRun, error) {
	var checks []checkRun
	for page := 1; ; page++ {
		var response struct {
			CheckRuns []checkRun `json:"check_runs"`
		}
		filter := "latest"
		if c.verifyIdentity {
			filter = "all"
		}
		path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?app_id=%d&filter=%s&per_page=100&page=%d", repo, url.PathEscape(sha), redHatKonfluxAppID, filter, page)
		if err := c.get(ctx, path, &response); err != nil {
			return nil, err
		}
		if (c.verifyMissingPRTriggers || c.verifyCommentTriggers) && response.CheckRuns == nil {
			return nil, errors.New("GitHub response is missing the check run inventory")
		}
		checks = append(checks, response.CheckRuns...)
		if len(response.CheckRuns) < 100 {
			return checks, nil
		}
	}
}

func checkRetagInputs(ctx context.Context, c githubClient, checker inputChecker, repo, sourceRepo string, result *Result, checks []checkRun, jobs []string) (map[string]string, []string, error) {
	unavailable := make(map[string]string)
	var warnings []string
	var lookupErrors []error
	files := make(map[string][]byte)
	readFile := func(path string) ([]byte, error) {
		if data, exists := files[path]; exists {
			return data, nil
		}
		data, err := c.file(ctx, sourceRepo, result.SHA, path)
		if err == nil {
			files[path] = data
		}
		return data, err
	}
	for _, job := range jobs {
		if !strings.HasPrefix(job, "retag-") {
			continue
		}
		var latest checkRun
		for _, check := range checks {
			if isKonflux(check) && check.Name == checkPrefix+job && check.ID > latest.ID {
				latest = check
			}
		}
		requirement, err := resolveImage(readFile, job, "https://github.com/"+repo, result.SHA)
		if err != nil {
			err = classify(ErrCheckInput, err)
			unavailable[job] = "cannot resolve input requirements: " + err.Error()
			lookupErrors = append(lookupErrors, err)
			result.Diagnostics = append(result.Diagnostics, CheckDiagnostic{Job: job, CheckRunID: latest.ID, Severity: DiagnosticError, Err: err})
			continue
		}
		jobChecker := checker
		if latest.Name == "" {
			jobChecker.logs = nil
		}
		reason, notes, diagnostics, err := jobChecker.check(ctx, latest, requirement)
		warnings = append(warnings, notes...)
		for _, issue := range diagnostics {
			issue.Job, issue.CheckRunID = job, latest.ID
			result.Diagnostics = append(result.Diagnostics, issue)
		}
		if reason != "" {
			unavailable[job] = requirement.image() + ": " + reason
		}
		if err != nil {
			lookupErrors = append(lookupErrors, err)
		}
	}
	return unavailable, uniqueMessages(warnings), errors.Join(lookupErrors...)
}

func uniqueMessages(messages []string) []string {
	var unique []string
	seen := make(map[string]bool)
	for _, message := range messages {
		if !seen[message] {
			unique = append(unique, message)
			seen[message] = true
		}
	}
	return unique
}
