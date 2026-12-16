// Command kv reads and writes a store directory.
//
//	kv [-dir kvs-data] set KEY VALUE | get KEY | rm KEY | stats | compact
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/AbdallahRashed/learning_GO/05-kvstore"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("kv", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("dir", "kvs-data", "store `directory`")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	a := fl.Args()
	usage := func() int {
		fmt.Fprintln(stderr, "usage: kv [-dir D] set KEY VALUE | get KEY | rm KEY | stats | compact")
		return 2
	}
	if len(a) == 0 {
		return usage()
	}
	s, err := kvstore.Open(*dir, kvstore.Options{})
	if err != nil {
		fmt.Fprintln(stderr, "kv:", err)
		return 1
	}
	defer s.Close()

	switch {
	case a[0] == "set" && len(a) == 3:
		err = s.Set([]byte(a[1]), []byte(a[2]))
	case a[0] == "get" && len(a) == 2:
		var v []byte
		if v, err = s.Get([]byte(a[1])); err == nil {
			fmt.Fprintf(stdout, "%s\n", v)
		}
	case a[0] == "rm" && len(a) == 2:
		err = s.Remove([]byte(a[1]))
	case a[0] == "compact" && len(a) == 1:
		before := s.Stats().LogBytes
		if err = s.Compact(); err == nil {
			fmt.Fprintf(stdout, "%d -> %d bytes\n", before, s.Stats().LogBytes)
		}
	case a[0] == "stats" && len(a) == 1:
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(s.Stats())
	default:
		return usage()
	}
	switch {
	case errors.Is(err, kvstore.ErrNotFound):
		fmt.Fprintln(stderr, "Key not found")
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "kv:", err)
		return 1
	}
	return 0
}
