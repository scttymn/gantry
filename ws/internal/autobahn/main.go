package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/scttymn/gantry/ws"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9001", "address to serve the echo endpoint on")
	check := flag.String("check", "", "instead of serving, check this Autobahn report index.json and exit non-zero on failures")
	exclude := flag.String("exclude", "", "comma-separated case patterns (path.Match, e.g. 12.*) that may fail without failing the check")
	flag.Parse()

	if *check != "" {
		if err := checkNoFailedCases(*check, splitList(*exclude)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	hub := ws.New(ws.Options{
		MaxMessageBytes: 64 << 20,
		SendBuffer:      4096,
		OriginPatterns:  []string{"*"},
	})
	defer hub.Close()

	echo := ws.Handler{
		OnMessage: func(c *ws.Client, msg []byte) { c.Send(msg) },
		OnBinary:  func(c *ws.Client, msg []byte) { c.SendBinary(msg) },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if err := hub.Accept(w, r, "", "", echo); err != nil {
			log.Printf("accept: %v", err)
		}
	})
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("autobahn echo server listening on %s", ln.Addr())
	log.Fatal(http.Serve(ln, mux))
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

var passingBehaviors = map[string]bool{
	"OK":            true,
	"NON-STRICT":    true,
	"INFORMATIONAL": true,
}

type caseResult struct {
	Behavior      string `json:"behavior"`
	BehaviorClose string `json:"behaviorClose"`
}

func checkNoFailedCases(file string, exclude []string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var report map[string]map[string]caseResult
	if err := json.Unmarshal(b, &report); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if len(report) == 0 {
		return fmt.Errorf("%s: no agents in report", file)
	}
	var failed, excused []string
	total := 0
	counts := map[string]int{}
	for agent, cases := range report {
		if len(cases) == 0 {
			return fmt.Errorf("%s: agent %s ran no cases", file, agent)
		}
		for id, r := range cases {
			total++
			counts[r.Behavior]++
			if passingBehaviors[r.Behavior] && passingBehaviors[r.BehaviorClose] {
				continue
			}
			line := fmt.Sprintf("%s %s: behavior=%s close=%s", agent, id, r.Behavior, r.BehaviorClose)
			if matchesAny(id, exclude) {
				excused = append(excused, line)
			} else {
				failed = append(failed, line)
			}
		}
	}
	sort.Strings(failed)
	sort.Strings(excused)
	fmt.Printf("autobahn: %d cases: %v\n", total, counts)
	for _, l := range excused {
		fmt.Printf("excluded failure: %s\n", l)
	}
	for _, l := range failed {
		fmt.Printf("FAILED: %s\n", l)
	}
	if len(failed) > 0 {
		return fmt.Errorf("autobahn: %d case(s) failed", len(failed))
	}
	return nil
}

func matchesAny(id string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, id); ok {
			return true
		}
	}
	return false
}
