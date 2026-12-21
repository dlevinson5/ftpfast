// Package ftpfast exposes build metadata shared by the commands.
package ftpfast

import (
	_ "embed"
	"strings"
)

//go:embed VERSION
var versionFile string

// Version is the build version read from the VERSION file.
var Version = strings.TrimSpace(versionFile)

// ClientBanner is the ftpfast program information line.
func ClientBanner() string { return "ftpfast " + Version + ", (c) David Levinson" }

// ServerBanner is the ftpfastsrv program information line.
func ServerBanner() string { return "ftpfastsrv " + Version + ", (c) David Levinson" }
