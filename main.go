// SPDX-License-Identifier: AGPL-3.0-or-later
//
// oncemsg-bridges runs several mautrix bridgev2 bridges inside one process.
// Each bridge keeps its own config, database, appservice registration,
// HTTP listener and log file, exactly as if it were a standalone
// mautrix-<network> binary, but they share one Go runtime.
//
//	oncemsg-bridges networks                         list compiled-in networks (JSON)
//	oncemsg-bridges <network> -e -c config.yaml      write example config
//	oncemsg-bridges <network> -g -c config.yaml -r registration.yaml
//	oncemsg-bridges <network> -c config.yaml         run one bridge (like mautrix-<network>)
//	oncemsg-bridges run [--control] [<network>=<config.yaml> ...]
//
// In `run` mode the host prints machine-readable status lines prefixed with
// "@oncemsg " on stdout. With --control it also reads JSON commands from
// stdin ({"op":"start","id":"whatsapp","config":"/path"} / {"op":"stop","id":"whatsapp"})
// and shuts down cleanly when stdin closes (i.e. when the parent app dies).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"sort"

	flag "maunium.net/go/mauflag"
)

var (
	Commit    = "unknown"
	BuildTime = "unknown"
)

func usage() {
	fmt.Fprintf(os.Stderr, `usage:
  oncemsg-bridges networks
  oncemsg-bridges <network> [-e] [-g] -c config.yaml [-r registration.yaml]
  oncemsg-bridges run [--control] [<network>=<config.yaml> ...]

networks: %v
`, networkIDs())
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch cmd := os.Args[1]; cmd {
	case "networks":
		type info struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		var out []info
		for _, id := range networkIDs() {
			n := networks[id]
			out = append(out, info{ID: id, Name: n.Name, Version: depVersion(n.Module)})
		}
		_ = json.NewEncoder(os.Stdout).Encode(out)
	case "run":
		os.Exit(runHost(os.Args[2:]))
	case "-h", "--help", "help":
		usage()
	default:
		n, ok := networks[cmd]
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown network %q\n\n", cmd)
			usage()
			os.Exit(2)
		}
		// Single-bridge mode: behave exactly like the upstream binary.
		flag.DefaultSet().InputArgs = os.Args[2:]
		m := n.build()
		m.Run()
	}
}

func networkIDs() []string {
	ids := make([]string, 0, len(networks))
	for id := range networks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// depVersion returns the version of a module compiled into this binary,
// e.g. "v0.2611.0" for go.mau.fi/mautrix-whatsapp.
func depVersion(module string) string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, d := range bi.Deps {
		if d.Path == module {
			if d.Replace != nil && d.Replace.Version == "(devel)" {
				// A copy with our patches (scripts/build-bridges.sh).
				return d.Version + "+oncemsg"
			}
			if d.Replace != nil && d.Replace.Version != "" {
				return d.Replace.Version
			}
			return d.Version
		}
	}
	return "unknown"
}
