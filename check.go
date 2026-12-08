// Package konfluxretest plans dependency-ordered Konflux retries for GitHub PRs and tags.
// Callers supply credentials explicitly; checking never posts comments or restarts jobs.
package konfluxretest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/vikin91/konflux-retest/internal/refs"
)

type (
	// Config supplies credentials and optional integrations for checking builds.
	// Its zero value uses anonymous HTTP requests without local commands or log access.
	Config struct {
		// VerifyRunIdentity requires evidence matching the PR or full tag ref for retries.
		// Only a scoped GitHub creation failure can authorize a retry without a PipelineRun.
		// Leave this enabled when using Jobs to automate retries.
		VerifyRunIdentity bool
		// VerifyMissingPRTriggers enables read-only discovery of starts for missing PR builds.
		VerifyMissingPRTriggers bool
		// VerifyCommentTriggers enables missing builds and verifies run identity and
		// the PipelineRun trigger before suggesting a command for either ref type.
		VerifyCommentTriggers bool
		GitHubToken           string
		QuayUsername          string
		QuayPassword          string

		// GitHubBaseURL overrides the API base for CheckPR and CheckTag. Empty uses https://api.github.com.
		// Use an absolute HTTP or HTTPS URL without user info, a query, or a fragment.
		// GitHubToken is sent to this server when set.
		GitHubBaseURL string
		// HTTPClient supplies transport and timeout settings. Nil uses a 30-second timeout.
		// The client is copied; redirect policies are set to protect service credentials.
		HTTPClient *http.Client
		// KonfluxToken returns a credential only for an explicitly trusted cluster API hostname.
		// The credential can also access Tekton Results. Lookups may call it concurrently.
		// Nil disables Konflux access.
		KonfluxToken func(context.Context, string) (string, error)
		// AllowKonfluxLookup optionally authorizes a lookup before KonfluxToken runs.
		// Lookups may call it concurrently with the check's GitHub App ID.
		AllowKonfluxLookup func(ctx context.Context, appID int64, apiHost, namespace string) bool
		// PullImage optionally verifies image existence. Return an empty reason on success,
		// a nonempty reason for a confirmed unusable image, or an error if inconclusive.
		// Use "image is missing" for confirmed absence. Reports summarize other diagnostics.
		PullImage func(ctx context.Context, image string) (reason string, err error)
	}

	// Action identifies the next step for the checked PR or tag.
	Action string

	// Result describes a retry decision, including partial results when checking fails.
	// Jobs contains only eligible retries; Warnings explains blocked jobs and uncertainty.
	Result struct {
		URL      string
		Tag      string
		SHA      string
		Action   Action
		Message  string
		Jobs     []string
		Warnings []string
		// Diagnostics provides classifiable errors and findings from identity and input checks.
		Diagnostics []CheckDiagnostic
		// MissingPRJobs lists missing builds with a verified PR comment trigger and ready inputs.
		// These builds still block downstream milestones until they pass.
		MissingPRJobs []string
		// MissingJobs lists builds that can be started when VerifyCommentTriggers is enabled.
		MissingJobs []string
		// StandalonePRJobs lists eligible PR builds that need a single-command comment.
		StandalonePRJobs []string
		// Runs exposes the latest scoped job observations. A newer unscoped
		// creation failure can withhold a retry while the verified run remains visible.
		Runs []Run
		// Advisories includes Conforma failures even outside retry prerequisites.
		Advisories []Advisory
		// StartFailures reports creation failures among the commit's fetched checks,
		// including checks whose PR or tag association cannot be verified.
		StartFailures []StartFailure
		prNumber      int
		prID          int64
		prHeadRef     string
	}

	// Run is stable check evidence. Eligible is assigned only by the retry planner.
	Run struct {
		Job                     string
		ID                      int64
		Status, Conclusion, URL string
		// IdentityKnown indicates that PipelineRun evidence matches the requested PR or tag.
		IdentityKnown bool
		// GitHubSuccess indicates a successful PR check whose PipelineRun could not be retrieved.
		GitHubSuccess bool
		Eligible      bool
		// ImageURL and ImageDigest contain a validated image reference and SHA-256 digest from a verified run.
		ImageURL, ImageDigest string
	}

	// Advisory is a policy finding for human review, not a retry or release gate.
	Advisory struct {
		ID                    int64
		Name, Conclusion, URL string
	}
)

const (
	// ActionNone indicates that no build retests are needed.
	ActionNone Action = "None"
	// ActionRetest indicates that Jobs can be retried now.
	ActionRetest Action = "Retest"
	// ActionWait indicates that checks or input readiness must be resolved first.
	ActionWait Action = "Wait"
	// ActionStartMissingBuilds indicates that MissingJobs can be started now.
	ActionStartMissingBuilds Action = "Start missing builds"
	// ActionBlocked indicates that a job needs a trigger or the trigger could not be verified.
	ActionBlocked Action = "Blocked"
	// ActionInvestigateMissingImages indicates confirmed or log-inferred missing inputs.
	ActionInvestigateMissingImages Action = "Investigate missing images"
)

// CheckPR checks the current head of an open PR in repo (OWNER/REPO).
// It returns a usable Result even on error; unaffected jobs may still be eligible.
// Use errors.Is with CheckErrorKind values to classify failures.
// A closed PR returns ActionNone. No environment variables or local logins are read.
func CheckPR(ctx context.Context, config Config, repo string, number int) (Result, error) {
	if !refs.ValidRepository(repo) || number <= 0 {
		return failedResult(Result{}, errors.New("repo must be OWNER/REPO and PR number must be positive"))
	}
	client, checker := config.clients()
	client.verifyMissingPRTriggers = config.VerifyMissingPRTriggers
	return checkPR(ctx, client, checker, repo, number)
}

// CheckTag resolves a fully qualified tag ref and checks its commit in repo (OWNER/REPO).
// Annotated tags are peeled by GitHub; a same-named branch cannot select another commit.
// It returns a usable Result even on error; unaffected jobs may still be eligible.
// Use errors.Is with CheckErrorKind values to classify failures.
func CheckTag(ctx context.Context, config Config, repo, tag string) (Result, error) {
	if !refs.ValidRepository(repo) || !refs.ValidTag(tag) {
		return failedResult(Result{}, errors.New("repo must be OWNER/REPO and tag must be a valid tag name"))
	}
	client, checker := config.clients()
	return checkTag(ctx, client, checker, repo, tag)
}

func (config Config) serviceHTTPClient() http.Client {
	httpClient := http.Client{Timeout: 30 * time.Second}
	if config.HTTPClient != nil {
		httpClient = *config.HTTPClient
	}
	httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return httpClient
}

func (config Config) clients() (githubClient, inputChecker) {
	httpClient := config.serviceHTTPClient()
	registryHTTP := httpClient
	registryHTTP.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" {
			return errors.New("unsupported registry redirect")
		}
		// Quay blobs can redirect to signed object-storage URLs.
		req.Header.Del("Authorization")
		req.Header.Del("Referer")
		return nil
	}
	baseURL := config.GitHubBaseURL
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	client := githubClient{
		verifyIdentity:        config.VerifyRunIdentity || config.VerifyCommentTriggers,
		verifyCommentTriggers: config.VerifyCommentTriggers,
		baseURL:               strings.TrimRight(baseURL, "/"),
		token:                 config.GitHubToken,
		http:                  &httpClient,
	}
	checker := inputChecker{
		registry: registryClient{
			baseURL: "https://quay.io", username: config.QuayUsername, password: config.QuayPassword,
			http: &registryHTTP,
		},
		pull: config.PullImage,
	}
	if config.KonfluxToken != nil {
		logs := &konfluxClient{http: &httpClient, token: config.KonfluxToken, allowLookup: config.AllowKonfluxLookup}
		client.identity = logs.runIdentity
		checker.logs = logs.evidence
	}
	return client, checker
}

// checkPR analyzes the open PR's head. The alternative /retest <job> branch:<branch>
// syntax may also work for PRs, but is unverified; PR output uses /konflux-retest <job>.
func checkPR(ctx context.Context, c githubClient, checker inputChecker, repo string, number int) (Result, error) {
	result := Result{URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)}
	var pr pullRequest
	if err := c.get(ctx, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), &pr); err != nil {
		return failedResult(result, err)
	}
	if pr.State != "open" {
		result.Action = ActionNone
		result.Message = "PR is not open."
		return result, nil
	}
	if pr.Head.SHA == "" {
		return failedResult(result, errors.New("GitHub returned an empty PR head SHA"))
	}
	result.SHA = pr.Head.SHA
	result.prNumber = number
	result.prID = pr.ID
	result.prHeadRef = pr.Head.Ref
	headRepo := pr.Head.Repo.FullName
	if headRepo == "" {
		headRepo = repo
	}
	return checkCommit(ctx, c, checker, repo, headRepo, result)
}

func checkTag(ctx context.Context, c githubClient, checker inputChecker, repo, tag string) (Result, error) {
	result := Result{URL: fmt.Sprintf("https://github.com/%s/tree/%s", repo, url.PathEscape("refs/tags/"+tag))}
	var commit struct {
		SHA string `json:"sha"`
	}
	err := c.get(ctx, fmt.Sprintf("/repos/%s/commits/%s", repo, url.PathEscape("refs/tags/"+tag)), &commit)
	if err == nil && commit.SHA == "" {
		err = errors.New("GitHub returned an empty tag commit SHA")
	}
	if err != nil {
		return failedResult(result, fmt.Errorf("resolve tag %q: %w", tag, err))
	}
	result.URL = fmt.Sprintf("https://github.com/%s/commit/%s", repo, commit.SHA)
	result.Tag = tag
	result.SHA = commit.SHA
	return checkCommit(ctx, c, checker, repo, repo, result)
}

// checkCommit shares retry planning and input checks between PR heads and tags.
func checkCommit(ctx context.Context, c githubClient, checker inputChecker, repo, sourceRepo string, result Result) (Result, error) {
	checks, err := c.checks(ctx, repo, result.SHA)
	if err != nil {
		return failedResult(result, err)
	}
	hasGitHubChecks := len(checks) > 0
	var startWarnings []string
	result.StartFailures, startWarnings = c.startFailures(ctx, checks, repo, sourceRepo, result)
	// Policy findings remain visible as commit-scoped advisories when run identity is unavailable.
	advisoryChecks := map[string]checkRun{}
	for _, check := range checks {
		job := strings.TrimPrefix(check.Name, checkPrefix)
		if isKonflux(check) && strings.HasPrefix(job, "acs-conforma-") && check.ID > advisoryChecks[job].ID {
			advisoryChecks[job] = check
		}
	}
	advisoryNames := make([]string, 0, len(advisoryChecks))
	for name := range advisoryChecks {
		advisoryNames = append(advisoryNames, name)
	}
	slices.Sort(advisoryNames)
	for _, name := range advisoryNames {
		check := advisoryChecks[name]
		if check.Status == "completed" && check.Conclusion != "success" && check.Conclusion != "skipped" {
			result.Advisories = append(result.Advisories, Advisory{ID: check.ID, Name: name, Conclusion: check.Conclusion, URL: reportURL(check.DetailsURL)})
		}
	}
	var identityErr error
	var identityWarnings []string
	const noVerifiedBuild = "No verified build checks match the requested tag or PR."
	if c.verifyIdentity && hasGitHubChecks {
		checks, identityWarnings, identityErr = c.scopeChecks(ctx, checks, repo, &result)
	}
	plan := planRetries(repo, checks, nil)
	var candidates, triggerWarnings []string
	var verified verifiedCommands
	retries := plan.jobs
	if c.verifyCommentTriggers {
		verified = c.verifyCommands(ctx, sourceRepo, result, plan)
		retries, candidates = verified.retries, verified.starts
	} else if c.verifyMissingPRTriggers && result.prNumber > 0 && len(plan.missingJobs) > 0 {
		candidates, triggerWarnings = c.verifyPRTriggers(ctx, sourceRepo, result.SHA, plan.missingJobs)
	}
	unavailable, warnings, inputErr := checkRetagInputs(ctx, c, checker, repo, sourceRepo, &result, checks, slices.Concat(retries, candidates))
	if len(unavailable) > 0 {
		plan = planRetries(repo, checks, unavailable)
	}
	if c.verifyCommentTriggers {
		plan.jobs = slices.DeleteFunc(plan.jobs, func(job string) bool { return !slices.Contains(retries, job) })
	}
	for _, job := range candidates {
		if reason := unavailable[job]; reason != "" {
			if c.verifyCommentTriggers {
				plan.waits = append(plan.waits, job+": "+reason+".")
			} else {
				triggerWarnings = append(triggerWarnings, fmt.Sprintf("cannot start missing build %s: %s.", job, reason))
			}
			continue
		}
		if c.verifyCommentTriggers {
			result.MissingJobs = append(result.MissingJobs, job)
		}
		if result.prNumber > 0 {
			result.MissingPRJobs = append(result.MissingPRJobs, job)
		}
	}
	if len(checks) == 0 && !c.verifyCommentTriggers {
		result.Action = ActionWait
		result.Message = noVerifiedBuild
		if !hasGitHubChecks {
			result.Message = "GitHub returned no check runs for this commit."
		}
		result.Warnings = slices.Concat(startWarnings, triggerWarnings, warnings)
		return result, inputErr
	}
	if len(checks) == 0 {
		plan.messages = nil
	}
	if c.verifyIdentity && !plan.hasScopedBuild && len(result.MissingJobs) == 0 && len(verified.blockers) == 0 {
		plan.noRetryAction = "Wait: " + noVerifiedBuild
	}
	result = resultFromPlan(result, plan, slices.Concat(identityWarnings, startWarnings, warnings, triggerWarnings))
	if result.Action != ActionRetest && len(result.MissingJobs) > 0 {
		result.Action, result.Message = ActionStartMissingBuilds, ""
	} else if (result.Action == ActionWait || result.Action == ActionNone) && len(verified.blockers) > 0 {
		result.Action, result.Message = ActionBlocked, strings.Join(verified.blockers, "\n")
		verified.blockers = nil
	}
	result.Warnings = append(result.Warnings, verified.blockers...)
	latest := map[string]checkRun{}
	for _, check := range checks {
		if isKonflux(check) && check.ID > latest[check.Name].ID {
			latest[check.Name] = check
		}
	}
	names := make([]string, 0, len(latest))
	for name := range latest {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		check := latest[name]
		job, prefixed := strings.CutPrefix(name, checkPrefix)
		checkURL := reportURL(check.DetailsURL)
		if check.isPRStartFailure() {
			checkURL = fmt.Sprintf("%s/checks?check_run_id=%d", result.URL, check.ID)
		}
		eligible := prefixed && slices.Contains(result.Jobs, job)
		if eligible && check.isPRStartFailure() && check.startFailure.Category.requiresPRTrigger() {
			result.StandalonePRJobs = append(result.StandalonePRJobs, job)
		}
		result.Runs = append(result.Runs, Run{Job: job, ID: check.ID, Status: check.Status, Conclusion: check.Conclusion, URL: checkURL, IdentityKnown: check.identityKnown, GitHubSuccess: check.githubSuccess, ImageURL: check.imageURL, ImageDigest: check.imageDigest, Eligible: eligible})
	}
	if result.prNumber > 0 && c.verifyCommentTriggers {
		result.StandalonePRJobs = standalonePRJobs(result, verified.prPatterns)
	}
	return result, errors.Join(identityErr, inputErr, verified.err)
}

func failedResult(result Result, err error) (Result, error) {
	result.Action = ActionWait
	result.Message = "Could not determine which jobs to retry."
	result.Warnings = []string{"error: " + err.Error()}
	result.Diagnostics = append(result.Diagnostics, CheckDiagnostic{Severity: DiagnosticError, Err: err})
	return result, err
}

func resultFromPlan(result Result, plan retryPlan, warnings []string) Result {
	missingImages := slices.ContainsFunc(plan.waits, func(message string) bool {
		return strings.HasSuffix(message, ": image is missing.") ||
			strings.HasSuffix(message, ": image is missing (docker pull).") ||
			strings.HasSuffix(message, ": Konflux reported image not found.")
	})
	result.Action = ActionNone
	switch {
	case len(plan.jobs) > 0:
		result.Action = ActionRetest
	case missingImages:
		result.Action = ActionInvestigateMissingImages
	case strings.HasPrefix(plan.noRetryAction, "Wait") || len(plan.waits) > 0:
		result.Action = ActionWait
	}
	result.Jobs = plan.jobs
	switch {
	case len(plan.jobs) > 0:
	case missingImages:
		result.Message = "Check the missing input images listed below."
	case len(plan.waits) > 0:
		result.Message = "Waiting for usable input images."
	default:
		result.Message = strings.TrimPrefix(plan.noRetryAction, "Wait: ")
	}
	result.Warnings = slices.Concat(plan.messages, plan.waits, warnings)
	return result
}
