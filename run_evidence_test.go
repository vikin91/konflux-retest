package konfluxretest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestScopeChecksPreservesIndependentResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fact := buildCheck("fact-on-push", "completed", "failure")
		older := buildCheck("checks", "completed", "success")
		checks := buildCheck("checks", "completed", "failure")
		checks.ID++
		c := githubClient{identity: func(ctx context.Context, check checkRun, _, _, _ string, _ int) (runObservation, error) {
			switch {
			case check.Name == fact.Name:
				<-ctx.Done()
				return runObservation{}, ctx.Err()
			case check.ID == checks.ID:
				time.Sleep(time.Second)
				return runObservation{matches: true}, nil
			default:
				t.Error("an older superseded run reached the identity lookup")
				return runObservation{}, errors.New("archive unavailable")
			}
		}}
		start := time.Now()
		scoped, warnings, err := c.scopeChecks(t.Context(), []checkRun{fact, older, checks}, "stackrox/fact", &Result{SHA: "head", Tag: "0.3.12"})
		if time.Since(start) != runLookupTimeout || !errors.Is(err, context.DeadlineExceeded) || len(warnings) != 1 {
			t.Fatalf("duration=%v warnings=%v err=%v", time.Since(start), warnings, err)
		}
		if len(scoped) != 2 || scoped[0].ID != checks.ID || !scoped[0].identityKnown || scoped[1].Status != "unknown" {
			t.Fatalf("missing partial results: %+v", scoped)
		}
		if plan := planRetries("stackrox/fact", scoped, nil); !slices.Equal(plan.jobs, []string{"checks"}) {
			t.Fatalf("lookup timeout suppressed an independent retry: %+v", plan)
		}
	})
}

func TestScopeChecksBoundsHistorySearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := githubClient{identity: func(ctx context.Context, _ checkRun, _, _, _ string, _ int) (runObservation, error) {
			timer := time.NewTimer(9 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				return runObservation{}, nil
			case <-ctx.Done():
				return runObservation{}, ctx.Err()
			}
		}}
		var checks []checkRun
		for id := range 10 {
			check := buildCheck("fact-on-push", "completed", "failure")
			check.ID = int64(id + 1)
			checks = append(checks, check)
		}
		start := time.Now()
		scoped, _, err := c.scopeChecks(t.Context(), checks, "stackrox/fact", &Result{SHA: "head", Tag: "0.3.12"})
		if time.Since(start) != scopeTimeout || !errors.Is(err, context.DeadlineExceeded) || len(scoped) != 1 || scoped[0].ID != 7 || scoped[0].Status != "unknown" {
			t.Fatalf("duration=%v scoped=%+v err=%v", time.Since(start), scoped, err)
		}
	})
}

func TestStrictIdentityPreservesMatchingRunsAndPartialResults(t *testing.T) {
	for name, tc := range map[string]struct {
		oldOutcome, newStatus, newOutcome string
		unknown                           bool
		startFailure                      bool
		want                              []string
	}{
		"later branch does not hide tag":               {"failure", "completed", "success", false, false, []string{"fact-on-push"}},
		"unknown later run withholds":                  {"failure", "completed", "failure", true, false, nil},
		"later failed start preserves earlier failure": {"failure", "completed", "failure", false, true, nil},
		"later failed start preserves earlier success": {"success", "completed", "failure", false, true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			checks := []checkRun{{App: checkApp{ID: redHatKonfluxAppID}, ID: 10, Name: checkPrefix + "fact-on-push", Status: "completed", Conclusion: tc.oldOutcome}, {App: checkApp{ID: redHatKonfluxAppID}, ID: 11, Name: checkPrefix + "fact-on-push", Status: tc.newStatus, Conclusion: tc.newOutcome}}
			if tc.startFailure {
				checks[1].Output.Title = "pipelinerun start failure"
			}
			c := githubClient{baseURL: "https://api.github.com", verifyIdentity: true, http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("filter") != "all" {
					t.Fatal("strict reads must include all check runs")
				}
				data, _ := json.Marshal(map[string]any{"check_runs": checks})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
			})}, identity: func(_ context.Context, c checkRun, _, _, _ string, _ int) (runObservation, error) {
				if c.ID == 11 {
					if tc.startFailure {
						t.Fatal("creation failure reached identity lookup")
					}
					if tc.unknown {
						return runObservation{}, errors.New("archive unavailable")
					}
					return runObservation{}, nil
				}
				return runObservation{matches: true}, nil
			}}
			result, err := checkCommit(t.Context(), c, inputChecker{}, "stackrox/fact", "stackrox/fact", Result{SHA: "head", Tag: "v0.3.77"})
			if !slices.Equal(result.Jobs, tc.want) || (err != nil) != tc.unknown {
				t.Fatal(result, err)
			}
			if !tc.unknown && !tc.startFailure && (len(result.Runs) != 1 || result.Runs[0].ID != 10 || !result.Runs[0].IdentityKnown || !result.Runs[0].Eligible) {
				t.Fatal(result.Runs)
			}
			if tc.startFailure {
				if result.Action != ActionWait || len(result.StartFailures) != 1 || result.StartFailures[0].CheckID != 11 || !strings.Contains(strings.Join(result.Warnings, "\n"), "PR or tag unknown") {
					t.Fatalf("missing separate creation failure evidence: %+v", result)
				}
				if len(result.Runs) != 1 || result.Runs[0].ID != 10 || !result.Runs[0].IdentityKnown || result.Runs[0].Eligible || result.Runs[0].Conclusion != tc.oldOutcome {
					t.Fatalf("creation failure replaced verified run or authorized a retry: %+v", result.Runs)
				}
			}
		})
	}
}

func TestGitHubSuccessRequiresAnExactPRAndUnavailablePipelineRun(t *testing.T) {
	for name, tc := range map[string]struct {
		prCount    int
		sha        string
		conclusion string
		missing    bool
		want       bool
	}{
		"should show a successful check for the current PR head": {1, "head", "success", true, true},
		"should withhold when GitHub lists no PR":                {0, "head", "success", true, false},
		"should withhold when GitHub lists multiple PRs":         {2, "head", "success", true, false},
		"should withhold when GitHub lists a stale head":         {1, "old", "success", true, false},
		"should withhold a failed check":                         {1, "head", "failure", true, false},
		"should withhold when identity validation fails":         {1, "head", "success", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			result := Result{SHA: "head", prNumber: 42, prID: 123, prHeadRef: "topic"}
			association := pullRequest{ID: result.prID, Number: result.prNumber}
			association.Head.SHA, association.Head.Ref = tc.sha, result.prHeadRef
			check := buildCheck("retag-fact", "completed", tc.conclusion)
			check.ID, check.HeadSHA = 10, result.SHA
			check.PullRequests = slices.Repeat([]pullRequest{association}, tc.prCount)
			lookupErr := errors.New("PipelineRun lookup failed")
			client := githubClient{identity: func(context.Context, checkRun, string, string, string, int) (runObservation, error) {
				return runObservation{unavailable: tc.missing}, lookupErr
			}}
			scoped, warnings, err := client.scopeChecks(t.Context(), []checkRun{check}, "stackrox/stackrox", &result)
			if len(scoped) != 1 || scoped[0].identityKnown || scoped[0].githubSuccess != tc.want || passed(scoped[0]) || retryable(scoped[0]) {
				t.Fatalf("unexpected scoped checks: %+v", scoped)
			}
			if !tc.want {
				if len(warnings) != 1 || !errors.Is(err, lookupErr) || scoped[0].Status != "unknown" {
					t.Fatalf("warnings=%v error=%v check=%+v", warnings, err, scoped[0])
				}
				return
			}
			if len(warnings) != 0 || err != nil || len(result.Diagnostics) != 1 ||
				result.Diagnostics[0].Severity != DiagnosticWarning || !errors.Is(result.Diagnostics[0].Err, lookupErr) ||
				scoped[0].Status != "completed" || scoped[0].Conclusion != "success" {
				t.Fatalf("warnings=%v error=%v check=%+v diagnostics=%+v", warnings, err, scoped[0], result.Diagnostics)
			}

			// A successful GitHub check still leaves the downstream bundle retry waiting.
			for _, job := range milestones[0] {
				if job != "retag-fact" {
					scoped = append(scoped, buildCheck(job, "completed", "success"))
				}
			}
			scoped = append(scoped, buildCheck("operator-bundle-on-push", "completed", "failure"))
			plan := planRetries("stackrox/stackrox", scoped, nil)
			if len(plan.jobs) != 0 || !slices.Contains(plan.messages, "Milestone 1 needs PipelineRun verification for retag-fact.") {
				t.Fatalf("unexpected retry plan: %+v", plan)
			}
		})
	}
}

func TestStrictTagAssessmentExcludesDeveloperConformaFromIdentity(t *testing.T) {
	const sha = "5c3cdb95be54e2b015f78e6cb5ff9198508373cd"
	const tag = "0.2.18"
	const repo = "stackrox/fact"
	dev := Advisory{ID: 133413328301, Name: "acs-conforma-dev-4-10 / fact-4-10", Conclusion: "failure", URL: "https://konflux-ui.apps.example.openshiftapps.com/ns/builds/pipelinerun/conforma-dev"}
	legacyDev := Advisory{ID: 27, Name: "acs-conforma-dev / fact", Conclusion: "cancelled", URL: "https://konflux-ui.apps.example.openshiftapps.com/ns/builds/pipelinerun/legacy-dev"}
	const missingID = "PipelineRun check-run-id annotation does not match the check"
	for name, tc := range map[string]struct {
		includeDev   bool
		job          string
		matches      bool
		missingID    bool
		githubStatus int
		wantAction   Action
		wantMessage  string
		wantWarning  string
		wantError    string
	}{
		"empty GitHub inventory":                          {wantAction: ActionWait, wantMessage: "GitHub returned no check runs for this commit."},
		"only excluded advisories":                        {includeDev: true, wantAction: ActionWait, wantMessage: "No verified build checks match the requested tag or PR."},
		"verified build beside excluded advisories":       {includeDev: true, job: "fact-on-push", matches: true, wantAction: ActionRetest},
		"build for a different ref":                       {includeDev: true, job: "fact-on-push", wantAction: ActionWait, wantMessage: "No verified build checks match the requested tag or PR."},
		"build identity failure":                          {includeDev: true, job: "fact-on-push", missingID: true, wantAction: ActionWait, wantWarning: missingID, wantError: missingID},
		"production Conforma component needs no identity": {job: "acs-conforma-prod-4-10 / fact-4-10", wantAction: ActionWait, wantMessage: "No verified build checks match the requested tag or PR.", wantWarning: "policy check"},
		"production Conforma summary needs no identity":   {job: "acs-conforma-prod-like-4-10", wantAction: ActionWait, wantMessage: "No verified build checks match the requested tag or PR.", wantWarning: "policy check"},
		"developer Conforma summary needs no identity":    {job: "acs-conforma-dev-4-10", wantAction: ActionWait, wantMessage: "No verified build checks match the requested tag or PR."},
		"unknown Konflux job still requires identity":     {job: "new-job", missingID: true, wantAction: ActionWait, wantWarning: "unknown Konflux check", wantError: missingID},
		"GitHub lookup failure":                           {githubStatus: http.StatusServiceUnavailable, wantAction: ActionWait, wantWarning: "HTTP 503", wantError: "HTTP 503"},
	} {
		t.Run(name, func(t *testing.T) {
			var checks []checkRun
			var wantAdvisories []Advisory
			if tc.includeDev {
				for _, a := range []Advisory{dev, legacyDev} {
					checks = append(checks, checkRun{App: checkApp{ID: redHatKonfluxAppID}, ID: a.ID, Name: checkPrefix + a.Name, Status: "completed", Conclusion: a.Conclusion, DetailsURL: a.URL})
				}
				wantAdvisories = append(wantAdvisories, legacyDev, dev)
			}
			if tc.job != "" {
				check := checkRun{App: checkApp{ID: redHatKonfluxAppID}, ID: 17, Name: checkPrefix + tc.job, Status: "completed", Conclusion: "failure", DetailsURL: "https://example.com/run"}
				checks = append(checks, check)
				if strings.HasPrefix(tc.job, "acs-conforma-") {
					wantAdvisories = append(wantAdvisories, Advisory{ID: check.ID, Name: tc.job, Conclusion: check.Conclusion, URL: check.DetailsURL})
				}
			}
			identityCalls := 0
			c := githubClient{baseURL: "https://api.github.com", verifyIdentity: true, http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				var body []byte
				switch r.URL.Path {
				case "/repos/" + repo + "/commits/refs/tags/" + tag:
					body, _ = json.Marshal(map[string]string{"sha": sha})
				case "/repos/" + repo + "/commits/" + sha + "/check-runs":
					if tc.githubStatus != 0 {
						status = tc.githubStatus
					}
					body, _ = json.Marshal(map[string]any{"check_runs": checks})
				default:
					t.Fatalf("unexpected GitHub request: %s", r.URL)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})}, identity: func(_ context.Context, check checkRun, gotRepo, gotSHA, gotTag string, pr int) (runObservation, error) {
				identityCalls++
				if check.ID != 17 || gotRepo != repo || gotSHA != sha || gotTag != tag || pr != 0 {
					t.Fatalf("unexpected identity lookup for %q (run %d) at %s %s tag %q PR %d", check.Name, check.ID, gotRepo, gotSHA, gotTag, pr)
				}
				const prefix = "pipelinesascode.tekton.dev/"
				annotations := map[string]string{
					prefix + "sha": sha, prefix + "repo-url": "https://github.com/" + repo,
					prefix + "event-type": "push", prefix + "branch": "refs/heads/main",
				}
				if !tc.missingID {
					annotations[prefix+"check-run-id"] = "17"
				}
				if tc.matches {
					annotations[prefix+"branch"] = "refs/tags/" + tag
				}
				data, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": "run", "namespace": "builds", "annotations": annotations}})
				matches, err := matchRunIdentity(data, "builds", "run", check.ID, gotRepo, gotSHA, gotTag, pr)
				return runObservation{matches: matches}, err
			}}
			result, err := checkTag(t.Context(), c, inputChecker{}, repo, tag)
			if (err != nil) != (tc.wantError != "") || err != nil && !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("assessment error = %v, want %q", err, tc.wantError)
			}
			wantLookup := tc.job != "" && !strings.HasPrefix(tc.job, "acs-conforma-")
			if (identityCalls == 1) != wantLookup || identityCalls > 1 {
				t.Fatalf("unexpected identity lookup count: %d", identityCalls)
			}
			if !slices.Equal(result.Advisories, wantAdvisories) {
				t.Fatalf("advisories = %+v, want %+v", result.Advisories, wantAdvisories)
			}
			if result.Action != tc.wantAction || tc.wantMessage != "" && result.Message != tc.wantMessage || !strings.Contains(strings.Join(result.Warnings, "\n"), tc.wantWarning) {
				t.Fatalf("unexpected assessment: %+v", result)
			}
			switch {
			case tc.wantAction == ActionRetest:
				if !slices.Equal(result.Jobs, []string{tc.job}) || len(result.Runs) != 1 || !result.Runs[0].IdentityKnown || !result.Runs[0].Eligible || len(result.Warnings) != 0 {
					t.Fatalf("verified retry should remain eligible: %+v", result)
				}
			case tc.missingID:
				if len(result.Jobs) != 0 || len(result.Runs) != 1 || result.Runs[0].IdentityKnown || result.Runs[0].Eligible || result.Runs[0].Status != "unknown" {
					t.Fatalf("failed verification must withhold retries: %+v", result)
				}
			case len(result.Jobs) != 0:
				t.Fatalf("unexpected retries: %v", result.Jobs)
			}
		})
	}
}
