package main

// These variables are set by goreleaser. version has no leading "v".
var (
	version string
	commit  string
	date    string
)

// defaultServerImage returns the krelay-server image released together with
// this binary, or the latest image for builds outside a release.
func defaultServerImage() string {
	tag := "latest"
	if version != "" {
		tag = "v" + version
	}
	return "ghcr.io/knight42/krelay-server:" + tag
}
