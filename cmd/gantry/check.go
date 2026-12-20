package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"github.com/scttymn/gantry/devcheck"
	"io"
)

var checkDevelopment = devcheck.Scan

func checkFlags() (fs *flag.FlagSet, strict, rules, asJSON, generated, local *bool) {
	fs = flagSet("check")
	strict = fs.Bool("strict", false, "fail on a violation or advisory finding")
	rules = fs.Bool("rules", false, "the rules, with their guidance")
	asJSON = fs.Bool("json", false, "as JSON, with stable field names (docs/development.md)")
	generated = fs.Bool("generated", false, "fail on generated Go (templ's, sqlc's) that isn't what its source makes")
	local = fs.Bool("local", false, "on this machine, not in the app's container")
	return fs, strict, rules, asJSON, generated, local
}

type checkReport struct {
	Violations int            `json:"violations"`
	Advisories int            `json:"advisories"`
	Findings   []checkFinding `json:"findings"`
}

type checkFinding struct {
	File string `json:"file"`
	// 0: the file as a whole
	Line int    `json:"line"`
	Rule string `json:"rule"`
	// "error" (a violation) or "advice"
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

type checkRule struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Purpose  string `json:"purpose"`
	Guidance string `json:"guidance"`
}

func developmentCheck(root string, args []string, out io.Writer) error {
	fs, strict, rules, asJSON, generated, local := checkFlags()
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *strict && *rules || *generated && (*strict || *rules || *asJSON) || *local && (*rules || *asJSON) {
		return usageError{}
	}
	if *generated {
		return generatedCheck(root, *local, out)
	}
	if *rules {
		var list []checkRule
		for _, rule := range devcheck.DefaultRules() {
			if !*asJSON {
				fmt.Fprintf(out, "%s [%s]: %s\n  %s\n", rule.ID, rule.Severity, rule.Purpose, rule.Guidance)
			}
			list = append(list, checkRule{rule.ID, rule.Severity, rule.Purpose, rule.Guidance})
		}
		if *asJSON {
			return json.NewEncoder(out).Encode(list)
		}
		return nil
	}
	report, err := staticCheck(root, *asJSON, out)
	if err != nil {
		return err
	}
	if !*asJSON && hasSQLC(root) {
		if err := generatedReady(root, *local); err != nil {
			fmt.Fprintf(out, "gantry check: %v; generated files were not checked\n", err)
		} else if err := generatedCheck(root, *local, out); err != nil {
			return err
		}
	}
	if *strict && (report.Violations > 0 || report.Advisories > 0) {
		return errExit(1)
	}
	return nil
}

func staticCheck(root string, asJSON bool, out io.Writer) (checkReport, error) {
	warnings, err := checkDevelopment(root)
	if err != nil {
		return checkReport{}, err
	}
	report := checkReport{Findings: []checkFinding{}}
	for _, w := range warnings {
		if w.Severity == devcheck.Violation {
			report.Violations++
		} else {
			report.Advisories++
		}
		report.Findings = append(report.Findings, checkFinding{w.File, w.Line, w.Rule, w.Severity, w.Message})
	}
	if asJSON {
		if err := json.NewEncoder(out).Encode(report); err != nil {
			return checkReport{}, err
		}
		return report, nil
	}
	for _, f := range report.Findings {
		location := f.File
		if f.Line > 0 {
			location = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		fmt.Fprintf(out, "%s: %s [%s]: %s\n", location, f.Severity, f.Rule, f.Message)
	}
	fmt.Fprintf(out, "gantry check: %d violation(s), %d advisory finding(s)\n", report.Violations, report.Advisories)
	return report, nil
}
