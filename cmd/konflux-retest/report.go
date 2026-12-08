package main

import (
	"fmt"
	"io"
	"strings"

	konfluxretest "github.com/vikin91/konflux-retest"
)

type commentReport struct {
	retries, starts, links []string
	posted                 bool
}

func buildComments(tag string, jobs []string) []string {
	comments := make([]string, 0, len(jobs))
	for _, job := range jobs {
		if tag == "" {
			comments = append(comments, "/konflux-retest "+job)
		} else {
			comments = append(comments, "/retest "+job+" tag:"+tag)
		}
	}
	return comments
}

func printResult(out io.Writer, result konfluxretest.Result, comments commentReport) {
	fmt.Fprintf(out, "---\n%s\n", result.URL)
	if result.Tag != "" {
		fmt.Fprintf(out, "Tag: %s\n", result.Tag)
	}
	fmt.Fprintf(out, "\nNext action: %s\n", result.Action)
	if result.Message != "" {
		fmt.Fprintln(out, result.Message)
	}
	var githubSuccesses []string
	for _, run := range result.Runs {
		if run.GitHubSuccess {
			githubSuccesses = append(githubSuccesses, run.Job)
		}
	}
	if len(githubSuccesses) > 0 {
		fmt.Fprintf(out, "GitHub checks passed: %s.\n", strings.Join(githubSuccesses, ", "))
	}
	if comments.posted {
		if len(comments.links) == 0 {
			fmt.Fprintln(out, "No comments confirmed.")
		}
		for _, link := range comments.links {
			fmt.Fprintln(out, "Posted", link)
		}
	} else {
		if result.Tag != "" && len(comments.retries)+len(comments.starts) > 0 {
			fmt.Fprintln(out, "Post each command below as a separate GitHub comment.")
		} else if len(result.StandalonePRJobs) > 0 {
			fmt.Fprintln(out, "Post each command as a separate GitHub comment.")
		}
		for _, command := range comments.retries {
			fmt.Fprintln(out, command)
		}
		if len(comments.starts) > 0 && result.Action != konfluxretest.ActionStartMissingBuilds {
			fmt.Fprintln(out, "\nStart missing builds:")
		}
		for _, command := range comments.starts {
			fmt.Fprintln(out, command)
		}
	}
	fmt.Fprintln(out, "\nWarnings:")
	if len(result.Warnings) == 0 {
		fmt.Fprintln(out, "None.")
	}
	for _, warning := range result.Warnings {
		fmt.Fprintln(out, warning)
	}
}
