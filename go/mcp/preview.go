// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"fmt"
	"strings"
)

// Transform previews are summaries by default (🎯T119). The agent's next step
// is to apply and then build, so echoing every hunk back costs it tokens and
// buys nothing a compiler will not say better. The default shows which files
// change and by how much, then as many whole hunks as fit a small budget;
// diff="full" returns every hunk and diff="none" only the counts.

const (
	// previewHunkBudget caps the hunk text in a summary preview, in bytes.
	previewHunkBudget = 900
	// previewFileList caps how many changed files a summary names.
	previewFileList = 8
)

// writeDiffs appends the diff section of a transform preview to sb, in the
// mode args["diff"] selects.
func (h *Handler) writeDiffs(sb *strings.Builder, args map[string]any, diffs []string) {
	root := ""
	if h.phase != nil && h.phase.model != nil {
		root = h.phase.model.Root
	}
	writeDiffSection(sb, root, optString(args, "diff"), diffs)
}

func writeDiffSection(sb *strings.Builder, root, mode string, diffs []string) {
	trim := func(d string) string {
		if root == "" {
			return d
		}
		d = strings.ReplaceAll(d, "a/"+root+"/", "a/")
		return strings.ReplaceAll(d, "b/"+root+"/", "b/")
	}
	if mode == "full" {
		for _, d := range diffs {
			sb.WriteString(trim(d))
			sb.WriteString("\n")
		}
		return
	}

	type fileStat struct {
		path        string
		plus, minus int
		hunks       []string
	}
	var stats []fileStat
	for _, d := range diffs {
		d = trim(d)
		var fs fileStat
		var cur strings.Builder
		for _, line := range strings.SplitAfter(d, "\n") {
			switch {
			case strings.HasPrefix(line, "+++ "):
				fs.path = strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, "+++ ")), "b/")
				continue
			case strings.HasPrefix(line, "--- "):
				continue
			case strings.HasPrefix(line, "@@"):
				if cur.Len() > 0 {
					fs.hunks = append(fs.hunks, cur.String())
					cur.Reset()
				}
			case strings.HasPrefix(line, "+"):
				fs.plus++
			case strings.HasPrefix(line, "-"):
				fs.minus++
			}
			cur.WriteString(line)
		}
		if cur.Len() > 0 {
			fs.hunks = append(fs.hunks, cur.String())
		}
		stats = append(stats, fs)
	}

	for i, fs := range stats {
		if i == previewFileList {
			fmt.Fprintf(sb, "  … and %d more file(s)\n", len(stats)-previewFileList)
			break
		}
		fmt.Fprintf(sb, "  %s (+%d -%d)\n", fs.path, fs.plus, fs.minus)
	}
	if mode == "none" {
		return
	}

	budget := previewHunkBudget
	shown, total := 0, 0
	var body strings.Builder
	for _, fs := range stats {
		total += len(fs.hunks)
		for _, hk := range fs.hunks {
			if len(hk) > budget {
				continue
			}
			if shown == 0 || !strings.Contains(body.String(), "--- "+fs.path+"\n") {
				fmt.Fprintf(&body, "--- %s\n", fs.path)
			}
			body.WriteString(hk)
			budget -= len(hk)
			shown++
		}
	}
	if shown > 0 {
		sb.WriteString("\n")
		sb.WriteString(body.String())
	}
	if shown < total {
		fmt.Fprintf(sb, "\n(%d of %d hunk(s) shown; diff=\"full\" for all)\n", shown, total)
	}
}
