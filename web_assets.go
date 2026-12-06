//go:build !pi_desktop_bridge

package main

import "embed"

//go:embed all:public
var assets embed.FS
