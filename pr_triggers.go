package konfluxretest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type (
	verifiedCommands struct {
		retries, starts, blockers []string
		prPatterns                map[string]*regexp.Regexp
		err                       error
	}
	pipelineRunDefinition struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   struct {
			Name         string            `yaml:"name"`
			GenerateName string            `yaml:"generateName"`
			Annotations  map[string]string `yaml:"annotations"`
		} `yaml:"metadata"`
	}
	githubTree struct {
		Truncated bool `json:"truncated"`
		Entries   []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
	}
)

func (c githubClient) verifyCommands(ctx context.Context, repo string, result Result, plan retryPlan) verifiedCommands {
	if len(plan.jobs)+len(plan.missingJobs) == 0 {
		return verifiedCommands{}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	definitions, lookupErr := c.pipelineRunDefinitions(ctx, repo, result.SHA)
	commands := verifiedCommands{prPatterns: make(map[string]*regexp.Regexp)}
	var triggerErrors []error
	if lookupErr != nil {
		triggerErrors = append(triggerErrors, lookupErr)
	}
	verify := func(jobs []string, missing bool) []string {
		var verified []string
		for _, job := range jobs {
			label := job
			var reason string
			switch matches := definitions[job]; {
			case lookupErr != nil:
				reason = "could not verify PipelineRun definitions in .tekton: " + lookupErr.Error()
			case len(matches) == 0:
				if missing {
					label += " (missing)"
				}
				reason = "a retest cannot start this job because the exact commit has no matching PipelineRun definition in .tekton."
			case len(matches) > 1:
				reason = "multiple matching PipelineRun definitions in .tekton at the requested commit"
			case result.Tag == "":
				pattern, patternErr := matches[0].prCommentPattern()
				if patternErr != nil {
					reason = patternErr.Error()
					triggerErrors = append(triggerErrors, fmt.Errorf("%s: %w", job, patternErr))
				} else if pattern == nil || !pattern.MatchString(prCommand(job)) {
					reason = "No matching PR comment trigger was verified."
				} else {
					commands.prPatterns[job] = pattern
				}
			}
			if reason != "" {
				commands.blockers = append(commands.blockers, label+": "+reason)
				continue
			}
			verified = append(verified, job)
		}
		return verified
	}
	commands.retries, commands.starts = verify(plan.jobs, false), verify(plan.missingJobs, true)
	commands.err = errors.Join(triggerErrors...)
	return commands
}

// pipelineRunDefinitions follows the PipelineRun names in the pinned .tekton tree.
func (c githubClient) pipelineRunDefinitions(ctx context.Context, repo, sha string) (map[string][]pipelineRunDefinition, error) {
	readTree := func(ref string, recursive bool) (githubTree, error) {
		path := "/repos/" + repo + "/git/trees/" + url.PathEscape(ref)
		if recursive {
			path += "?recursive=1"
		}
		var tree githubTree
		if err := c.get(ctx, path, &tree); err != nil {
			return tree, err
		}
		if tree.Truncated || tree.Entries == nil {
			return tree, errors.New("GitHub returned an incomplete Git tree")
		}
		return tree, nil
	}
	root, err := readTree(sha, false)
	if err != nil {
		return nil, err
	}
	for _, entry := range root.Entries {
		if entry.Path != ".tekton" {
			continue
		}
		if entry.Type != "tree" || entry.SHA == "" {
			return nil, errors.New(".tekton is not a Git directory")
		}
		tree, err := readTree(entry.SHA, true)
		if err != nil {
			return nil, err
		}
		definitions := make(map[string][]pipelineRunDefinition)
		for _, file := range tree.Entries {
			if file.Type != "blob" || (!strings.HasSuffix(file.Path, ".yaml") && !strings.HasSuffix(file.Path, ".yml")) {
				continue
			}
			data, err := c.file(ctx, repo, sha, ".tekton/"+file.Path)
			if err != nil {
				return nil, err
			}
			runs, err := parsePipelineRuns(data)
			if err != nil {
				return nil, fmt.Errorf("read PipelineRun definitions from %q: %w", file.Path, err)
			}
			for _, run := range runs {
				name := strings.TrimSuffix(run.name(), "-")
				definitions[name] = append(definitions[name], run)
			}
		}
		return definitions, nil
	}
	return nil, nil
}

func standalonePRJobs(result Result, patterns map[string]*regexp.Regexp) []string {
	var jobs, commands []string
	for _, job := range slices.Concat(result.Jobs, result.MissingJobs) {
		if !slices.Contains(result.StandalonePRJobs, job) {
			jobs = append(jobs, job)
			commands = append(commands, prCommand(job))
		}
	}
	batch := strings.Join(commands, "\n")
	for _, job := range jobs {
		if !patterns[job].MatchString(batch) {
			return append(result.StandalonePRJobs, jobs...)
		}
	}
	return result.StandalonePRJobs
}

// verifyPRTriggers checks commands against PipelineRun definitions at the PR head.
func (c githubClient) verifyPRTriggers(ctx context.Context, sourceRepo, sha string, jobs []string) (verified, warnings []string) {
	if len(jobs) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, job := range jobs {
		if ctx.Err() != nil {
			warnings = append(warnings, "could not finish verifying PR build triggers: "+ctx.Err().Error())
			break
		}
		// shortcut: check the supported repositories' filename conventions; discover files if those conventions diverge.
		filename := job + ".yaml"
		if component, build := strings.CutSuffix(job, "-on-push"); build {
			filename = component + "-build.yaml"
		}
		path := ".tekton/" + filename
		data, err := c.file(ctx, sourceRepo, sha, path)
		if err != nil {
			if !errors.Is(err, githubStatusError(http.StatusNotFound)) {
				warnings = append(warnings, fmt.Sprintf("could not verify comment trigger for %s: %v", job, err))
			}
			continue
		}
		matches, err := matchesPRTrigger(data, job)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("could not verify comment trigger for %s in %s: %v", job, path, err))
		} else if matches {
			verified = append(verified, job)
		}
	}
	return verified, warnings
}

// matchesPRTrigger accepts comment triggers without unverified path or label filters.
func matchesPRTrigger(data []byte, job string) (bool, error) {
	runs, err := parsePipelineRuns(data)
	if err != nil {
		return false, err
	}
	matched := false
	for _, run := range runs {
		if run.name() != job {
			continue
		}
		pattern, err := run.prCommentPattern()
		if err != nil {
			return false, err
		}
		matched = matched || pattern != nil && pattern.MatchString(prCommand(job))
	}
	return matched, nil
}

func parsePipelineRuns(data []byte) ([]pipelineRunDefinition, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var runs []pipelineRunDefinition
	for {
		var document pipelineRunDefinition
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			return runs, nil
		} else if err != nil {
			return nil, errors.New("invalid PipelineRun YAML")
		}
		if document.Kind == "PipelineRun" && (document.APIVersion == "tekton.dev/v1" || document.APIVersion == "tekton.dev/v1beta1") {
			runs = append(runs, document)
		}
	}
}

func (run pipelineRunDefinition) name() string {
	if run.Metadata.GenerateName != "" {
		return run.Metadata.GenerateName
	}
	return run.Metadata.Name
}

func (run pipelineRunDefinition) prCommentPattern() (*regexp.Regexp, error) {
	annotations := run.Metadata.Annotations
	pattern := annotations[pacAnnotationPrefix+"on-comment"]
	labels := strings.TrimSpace(annotations[pacAnnotationPrefix+"on-label"])
	if pattern == "" || (labels != "" && labels != "[]") ||
		annotations[pacAnnotationPrefix+"on-path-change"] != "" || annotations[pacAnnotationPrefix+"on-path-change-ignore"] != "" ||
		annotations[pacAnnotationPrefix+"on-path-changed"] != "" || annotations[pacAnnotationPrefix+"on-path-changed-ignore"] != "" {
		return nil, nil
	}
	trigger, err := regexp.Compile(pattern)
	if err != nil {
		return nil, errors.New("invalid on-comment pattern")
	}
	return trigger, nil
}
