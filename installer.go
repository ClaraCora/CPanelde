// Package installer exposes code shared with the signed, standalone install.sh.
package installer

import (
	_ "embed"
	"strings"
)

//go:embed install.sh
var script string

// PanelArchiveDownloader returns the same shell implementation older Agents
// receive when they invoke the signed installer from an upgrade task.
func PanelArchiveDownloader() string {
	const begin = "# BEGIN panel archive downloader\n"
	const end = "# END panel archive downloader\n"
	_, rest, found := strings.Cut(script, begin)
	body, _, closed := strings.Cut(rest, end)
	if !found || !closed {
		panic("missing panel archive downloader in embedded install.sh")
	}
	return body
}
