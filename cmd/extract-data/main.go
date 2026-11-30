package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/thepeacockproject/Octopussy/internal/content"
)

type Exchange struct {
	Method    string  `json:"method"`
	URL       string  `json:"url"`
	Timestamp string  `json:"timestamp"`
	Request   Message `json:"request"`
	Response  Message `json:"response"`
}

type Message struct {
	Status  string            `json:"status,omitempty"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

type fileRef struct {
	index int
	path  string
}

type target struct {
	method string
	pick   func(refs []fileRef) (fileRef, error)
	handle func(body json.RawMessage, outBase string) error
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: extract-data <extracted-dir> [output-base]")
	}

	flag.Parse()

	if flag.NArg() < 1 {
		flag.Usage()
		return fmt.Errorf("missing extracted directory argument")
	}

	srcDir := flag.Arg(0)
	outBase := "data"
	if flag.NArg() >= 2 {
		outBase = flag.Arg(1)
	}

	if fi, err := os.Stat(srcDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("extracted directory not found: %s", srcDir)
	}

	byMethod := map[string][]fileRef{}

	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}

		base := strings.TrimSuffix(e.Name(), ".json")
		idxStr, rest, ok := strings.Cut(base, "_")
		if !ok {
			continue
		}

		idx, err := strconv.Atoi(idxStr)
		if err != nil {
			continue
		}

		method := methodName(rest)
		byMethod[method] = append(byMethod[method], fileRef{index: idx, path: filepath.Join(srcDir, e.Name())})
	}

	targets := []target{
		{"KntInventoryService_GetUnlockables", pickHighest, writeUnlockables},
		{"KntProgressionService_GetChallenges", pickChallengesAll, writeChallenges},
		{"KntAggregateService_GetMenuContent", pickHighest, writeMenuContent},
	}

	for _, t := range targets {
		refs := byMethod[t.method]
		if len(refs) == 0 {
			return fmt.Errorf("no extracted file found for %s", t.method)
		}

		best, err := t.pick(refs)
		if err != nil {
			return err
		}

		raw, err := os.ReadFile(best.path)
		if err != nil {
			return err
		}

		// Strip (potential) UTF-8 BOM
		raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))

		var ex Exchange
		if err := json.Unmarshal(raw, &ex); err != nil {
			return fmt.Errorf("parse %s: %w", best.path, err)
		}

		if err := t.handle(ex.Response.Body, outBase); err != nil {
			return err
		}

		fmt.Printf("%s -> %s (index %d)\n", t.method, filepath.Base(best.path), best.index)
	}

	return nil
}

func methodName(base string) string {
	segments := strings.Split(base, "_")
	if len(segments) < 2 {
		return base
	}

	return segments[len(segments)-2] + "_" + segments[len(segments)-1]
}

func pickHighest(refs []fileRef) (fileRef, error) {
	best := refs[0]
	for _, r := range refs[1:] {
		if r.index > best.index {
			best = r
		}
	}

	return best, nil
}

func pickChallengesAll(refs []fileRef) (fileRef, error) {
	var all []fileRef
	for _, r := range refs {
		if challengeQuery(r.path) == "all" {
			all = append(all, r)
		}
	}

	if len(all) == 0 {
		return fileRef{}, fmt.Errorf("no GetChallenges file with query \"all\"")
	}

	return pickHighest(all)
}

func challengeQuery(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))

	var ex Exchange
	if err := json.Unmarshal(raw, &ex); err != nil {
		return ""
	}

	var body struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(ex.Request.Body, &body); err != nil {
		return ""
	}

	return body.Query
}

func writeUnlockables(body json.RawMessage, outBase string) error {
	var entries []content.Unlockable
	if err := json.Unmarshal(body, &entries); err != nil {
		return err
	}

	return writeIndented(filepath.Join(outBase, "unlockables.json"), entries)
}

func writeChallenges(body json.RawMessage, outBase string) error {
	var entries []content.Challenge
	if err := json.Unmarshal(body, &entries); err != nil {
		return err
	}

	return writeIndented(filepath.Join(outBase, "challenges.json"), entries)
}

func writeMenuContent(body json.RawMessage, outBase string) error {
	var doc content.MenuContent
	if err := json.Unmarshal(body, &doc); err != nil {
		return err
	}

	if err := writeIndented(filepath.Join(outBase, "menu", "mission_lists.json"), doc.MissionLists); err != nil {
		return err
	}

	if err := writeIndented(filepath.Join(outBase, "menu", "player_levels.json"), doc.PlayerLevels); err != nil {
		return err
	}

	for _, m := range doc.Missions {
		if m.Id == "" {
			return fmt.Errorf("mission entry has no id")
		}

		if err := writeIndented(filepath.Join(outBase, "missions", m.Id+".json"), m); err != nil {
			return err
		}
	}

	return nil
}

func writeIndented(path string, v any) error {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}

	out = append(out, '\n')

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	return os.WriteFile(path, out, 0o644)
}
