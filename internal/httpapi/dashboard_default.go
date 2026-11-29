//go:build !dashboard

package httpapi

import "embed"

const dashboardEnabled = false

var dashboardFiles embed.FS
