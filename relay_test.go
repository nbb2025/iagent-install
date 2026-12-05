package main

import (
	"runtime/debug"
	"testing"
)

func TestRelayVersionPrefersReleaseVersion(t *testing.T) {
	previous := agentVersion
	t.Cleanup(func() { agentVersion = previous })
	agentVersion = "v0.2.0"
	if got := relayVersion(); got != "v0.2.0" {
		t.Fatalf("relayVersion() = %q, want v0.2.0", got)
	}

	agentVersion = ""
	want := "dev"
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "(devel)" && info.Main.Version != "" {
			want = info.Main.Version
		} else {
			for _, setting := range info.Settings {
				if setting.Key == "vcs.revision" && len(setting.Value) >= 12 {
					want = setting.Value[:12]
					break
				}
			}
		}
	}
	if got := relayVersion(); got != want {
		t.Fatalf("relayVersion() without release version = %q, want %q", got, want)
	}
}
