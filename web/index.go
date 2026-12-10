package web

import (
	"embed"
	"fmt"
	"io/fs"
)

// IndexTmpl html template for the start page
//
//go:embed index.html
var IndexTmpl string

//go:embed all:dashboard
var Dashboard embed.FS

//go:embed robots.txt
var WebFs embed.FS

func DashboardFS() (fs.FS, error) {
	subFS, err := fs.Sub(Dashboard, "dashboard")
	if err != nil {
		return nil, fmt.Errorf("failed to get dashboard sub-filesystem: %w", err)
	}

	return subFS, nil
}
