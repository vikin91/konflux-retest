package konfluxretest

import (
	"slices"
	"strings"
)

// PRPostingComments returns the PR comment bodies in posting order, or nil if there are no commands.
// It batches regular commands and uses separate comments for whole-comment triggers.
func PRPostingComments(result Result) []string {
	var batch, standalone []string
	missing := result.MissingJobs
	if missing == nil {
		missing = result.MissingPRJobs
	}
	for _, job := range slices.Concat(result.Jobs, missing) {
		command := prCommand(job)
		if slices.Contains(result.StandalonePRJobs, job) {
			standalone = append(standalone, command)
		} else {
			batch = append(batch, command)
		}
	}
	if len(batch) > 0 {
		return append([]string{strings.Join(batch, "\n")}, standalone...)
	}
	return standalone
}

func prCommand(job string) string { return "/konflux-retest " + job }
