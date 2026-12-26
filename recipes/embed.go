// Package recipes embeds the built-in recipes.
package recipes

import "embed"

//go:embed *.yaml
var FS embed.FS
