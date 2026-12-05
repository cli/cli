// Package ci provides helpers for detecting CI/CD execution environments.
package ci

import "os"

// IsCI determines if the current execution context is within a known CI/CD system.
// This is based on https://github.com/watson/ci-info/blob/HEAD/index.js.
func IsCI() bool {
	return IsCIWithEnv(os.LookupEnv)
}

// IsCIWithEnv determines if the execution context described by lookupEnv is
// within a known CI/CD system. If lookupEnv is nil, os.LookupEnv is used.
func IsCIWithEnv(lookupEnv func(string) (string, bool)) bool {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	get := func(key string) string {
		v, _ := lookupEnv(key)
		return v
	}
	return get("CI") != "" || // GitHub Actions, Travis CI, CircleCI, Cirrus CI, GitLab CI, AppVeyor, CodeShip, dsari
		get("BUILD_NUMBER") != "" || // Jenkins, TeamCity
		get("RUN_ID") != "" // TaskCluster, dsari
}

// IsGitHubActions determines if the current execution context is within GitHub Actions.
// GitHub Actions sets the GITHUB_ACTIONS environment variable to "true" for all steps.
// See https://docs.github.com/en/actions/learn-github-actions/variables#default-environment-variables.
func IsGitHubActions() bool {
	return IsGitHubActionsWithEnv(os.LookupEnv)
}

// IsGitHubActionsWithEnv reports whether lookupEnv indicates execution within
// GitHub Actions. If lookupEnv is nil, os.LookupEnv is used.
func IsGitHubActionsWithEnv(lookupEnv func(string) (string, bool)) bool {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	v, _ := lookupEnv("GITHUB_ACTIONS")
	return v == "true"
}
