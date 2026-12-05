// Command fcns-cache inspects and checks an FCN-S cache directory.
//
//	fcns-cache -c fcns.yaml stats    open the cache (restoring the index) and print its state
//	fcns-cache -c fcns.yaml verify   also read every object and drop corrupt ones
//
// The cache must not be in use by another process (it is locked).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"fcns/internal/config"
)

func main() {
	path := flag.String("c", "fcns.yaml", "configuration file")
	flag.Parse()
	cmd := flag.Arg(0)
	if cmd != "stats" && cmd != "verify" {
		fmt.Fprintln(os.Stderr, "usage: fcns-cache -c fcns.yaml stats|verify")
		os.Exit(2)
	}
	if err := run(*path, cmd); err != nil {
		fmt.Fprintln(os.Stderr, "fcns-cache:", err)
		os.Exit(1)
	}
}

func run(path, cmd string) error {
	f, err := config.Load(path)
	if err != nil {
		return err
	}
	s, err := f.Cache.Open()
	if err != nil {
		return err
	}
	defer s.Close()
	out := map[string]any{"stats": s.Stats()}
	if cmd == "verify" {
		checked, removed, err := s.Verify()
		if err != nil {
			return err
		}
		out["verify"] = map[string]int{"checked": checked, "removed": removed}
		out["stats"] = s.Stats()
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
