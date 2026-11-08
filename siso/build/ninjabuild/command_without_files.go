// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package ninjabuild

import (
	"path"
	"strings"
	"sync"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// wordBreaks are the characters that end a word of a command: whitespace,
// quotes, the backslash before an escaped quote, and the punctuation of
// shells and Ninja that may stand next to a path, such as "=" in
// --out=dir/file, ":" in search paths and "$" in ${dir}/file.
const wordBreaks = " \t\n\"'\\=:,;(){}<>|&$`"

// commandStarts are the word breaks after which the shell starts a command.
// A quote after -c, as in bash -c "rm -f ...", starts one too.
const commandStarts = "&|;(`"

// commandWithoutFiles returns the command of edge as the Ninja file writes
// it, before evaluation, with each word that is an input or output of the
// edge replaced by "_", and each other word that contains a slash
// shortened to its base name. A word where the shell starts a command is
// shortened to its base name too, so each program keeps its name. Edges
// that run the same programs the same way on different files get the same
// text.
func commandWithoutFiles(edge *ninjautil.Edge) string {
	files := make(map[string]bool)
	for _, n := range edge.Ins() {
		files[n.Path()] = true
	}
	for _, n := range edge.Outputs() {
		files[n.Path()] = true
	}
	command := edge.RawBinding("command")
	var text strings.Builder
	commandStart := true
	var previous string
	for command != "" {
		end := strings.IndexAny(command, wordBreaks)
		if end < 0 {
			end = len(command)
		}
		word := command[:end]
		switch {
		case files[word] && !commandStart:
			text.WriteString("_")
		case strings.Contains(word, "/"):
			text.WriteString(path.Base(word))
		default:
			text.WriteString(word)
		}
		if word != "" {
			commandStart = false
			previous = word
		}
		next := min(end+1, len(command))
		wordBreak := command[end:next]
		text.WriteString(wordBreak)
		if strings.ContainsAny(wordBreak, commandStarts) || (strings.ContainsAny(wordBreak, `"'`) && previous == "-c") {
			commandStart = true
		}
		command = command[next:]
	}
	return text.String()
}

// commandDigests are the digests of the commands of edges without their
// files, computed once for each edge: the start of a build reads one for
// every recorded peak, and each step that runs locally reads one again.
type commandDigests struct {
	mu     sync.Mutex
	byEdge map[*ninjautil.Edge]build.CommandDigest
}

func newCommandDigests() *commandDigests {
	return &commandDigests{byEdge: make(map[*ninjautil.Edge]build.CommandDigest)}
}

// of returns the digest of the command of edge without its files.
func (c *commandDigests) of(edge *ninjautil.Edge) build.CommandDigest {
	c.mu.Lock()
	d, ok := c.byEdge[edge]
	c.mu.Unlock()
	if ok {
		return d
	}
	d = build.DigestCommand(commandWithoutFiles(edge))
	c.mu.Lock()
	c.byEdge[edge] = d
	c.mu.Unlock()
	return d
}
