//go:build dashboard

package httpapi

import "embed"

const dashboardEnabled = true

//go:embed dashboard-dist/index.html dashboard-dist/assets
var dashboardFiles embed.FS
