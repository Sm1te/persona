package local

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/taskworkspace"
	"github.com/nwverse/persona/server/internal/taskworkspace/local/managedworkspace"
)

const partialCloneConfigRegexp = `^(remote\..+\.(promisor|partialclonefilter)|extensions\.partialclone|core\.partialclonefilter)$`

type localPartialCloneInfo struct {
	PartialClone bool
	Remote       string
	Promisor     bool
	Filter       string
	FilterKey    string
}

type localRemotePartialConfig struct {
	promisor  bool
	filter    string
	filterKey string
}

// localObjectsMissingReason builds an actionable, offline-inspected diagnostic for
// local_objects_missing without leaking raw object IDs or remote credentials.
func (e *Executor) localObjectsMissingReason(ctx context.Context, r *taskworkspace.Instance) string {
	lang := i18n.From(ctx)
	if r == nil || r.CommonDir == "" {
		return i18n.T(lang, "task-workspaces.local_objects_missing")
	}
	repoPath := offlineLocalRepoPath(ctx, r.CommonDir)
	if repoPath == "" {
		return i18n.T(lang, "task-workspaces.local_objects_missing")
	}
	ref := safeLocalTargetRef(r)
	info := inspectLocalPartialClone(ctx, r.CommonDir)
	return formatLocalObjectsMissingReason(lang, repoPath, ref, info)
}

// offlineLocalRepoPath returns the local checkout root (or bare CommonDir) using only
// offline Git reads (GIT_NO_LAZY_FETCH=1, GIT_ALLOW_PROTOCOL=).
func offlineLocalRepoPath(ctx context.Context, commonDir string) string {
	if commonDir == "" {
		return ""
	}
	if filepath.Base(commonDir) == ".git" {
		main := filepath.Dir(commonDir)
		if top, err := managedworkspace.ReadGit(ctx, main, "rev-parse", "--show-toplevel"); err == nil && top != "" {
			return realPath(main)
		}
	}
	return commonDir
}

// inspectLocalPartialClone reads only promisor and partialclonefilter keys from the
// repository's local Git config offline; remote URLs and credentials are never read.
func inspectLocalPartialClone(ctx context.Context, commonDir string) localPartialCloneInfo {
	out, err := managedworkspace.ReadGit(ctx, commonDir, "config", "--local", "--get-regexp", partialCloneConfigRegexp)
	if err != nil && out == "" {
		return localPartialCloneInfo{}
	}
	return parseLocalPartialCloneConfig(out)
}

func parseLocalPartialCloneConfig(raw string) localPartialCloneInfo {
	remotes := make(map[string]*localRemotePartialConfig)
	ensure := func(name string) *localRemotePartialConfig {
		cfg := remotes[name]
		if cfg == nil {
			cfg = &localRemotePartialConfig{}
			remotes[name] = cfg
		}
		return cfg
	}

	var extRemote, coreFilter string
	var unsafePartial bool

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, val, _ := strings.Cut(line, " ")
		val = strings.TrimSpace(val)
		switch {
		case strings.HasPrefix(strings.ToLower(key), "remote."):
			rest := key[len("remote."):]
			dot := strings.LastIndexByte(rest, '.')
			if dot <= 0 || dot == len(rest)-1 {
				continue
			}
			name := rest[:dot]
			field := strings.ToLower(rest[dot+1:])
			if !isSafeGitRemoteName(name) {
				if field == "promisor" && strings.EqualFold(val, "true") || field == "partialclonefilter" && val != "" {
					unsafePartial = true
				}
				continue
			}
			cfg := ensure(name)
			switch field {
			case "promisor":
				cfg.promisor = strings.EqualFold(val, "true")
			case "partialclonefilter":
				cfg.filter = safePartialCloneFilter(val)
				if cfg.filter != "" {
					cfg.filterKey = "remote." + name + ".partialclonefilter"
				} else {
					cfg.filterKey = ""
				}
			}
		case strings.EqualFold(key, "extensions.partialclone"):
			if isSafeGitRemoteName(val) {
				extRemote = val
			} else if val != "" {
				unsafePartial = true
			}
		case strings.EqualFold(key, "core.partialclonefilter"):
			coreFilter = safePartialCloneFilter(val)
		}
	}

	if extRemote != "" {
		cfg := ensure(extRemote)
		cfg.promisor = true
		if cfg.filter == "" && coreFilter != "" {
			cfg.filter = coreFilter
			cfg.filterKey = "core.partialclonefilter"
		}
	} else if coreFilter != "" {
		hasRemoteFilter := false
		for _, cfg := range remotes {
			if cfg.filter != "" {
				hasRemoteFilter = true
				break
			}
		}
		if !hasRemoteFilter {
			cfg := ensure("origin")
			cfg.filter = coreFilter
			cfg.filterKey = "core.partialclonefilter"
		}
	}

	if cfg := remotes["origin"]; cfg != nil && (cfg.promisor || cfg.filter != "") {
		return localPartialCloneInfo{
			PartialClone: true,
			Remote:       "origin",
			Promisor:     cfg.promisor,
			Filter:       cfg.filter,
			FilterKey:    cfg.filterKey,
		}
	}
	var names []string
	for name, cfg := range remotes {
		if cfg.promisor || cfg.filter != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(names) > 0 {
		name := names[0]
		cfg := remotes[name]
		return localPartialCloneInfo{
			PartialClone: true,
			Remote:       name,
			Promisor:     cfg.promisor,
			Filter:       cfg.filter,
			FilterKey:    cfg.filterKey,
		}
	}
	if unsafePartial {
		return localPartialCloneInfo{PartialClone: true, Remote: "origin", Promisor: true}
	}
	return localPartialCloneInfo{}
}

func formatLocalObjectsMissingReason(lang i18n.Lang, repoPath, ref string, info localPartialCloneInfo) string {
	if repoPath == "" {
		return i18n.T(lang, "task-workspaces.local_objects_missing")
	}
	if !isSafeGitRefLabel(ref) {
		ref = "HEAD"
	}
	quotedRepo := shellQuote(repoPath)
	if !info.PartialClone {
		return i18n.T(lang, "task-workspaces.local_objects_missing_corrupt", i18n.Args{
			"ref":  ref,
			"repo": quotedRepo,
		})
	}
	remote := info.Remote
	if !isSafeGitRemoteName(remote) {
		remote = "origin"
	}
	mode := partialCloneModeSummary(info)
	hydrateCmd := fmt.Sprintf("cd %s && git rev-list --objects --no-walk --missing=print %s -- | sed -n 's/^?//p' | xargs git fetch --no-tags %s",
		quotedRepo, ref, remote)
	if info.FilterKey != "" {
		unsetCmd := "git config --unset " + info.FilterKey
		return i18n.T(lang, "task-workspaces.local_objects_missing_partial_filter", i18n.Args{
			"mode":        mode,
			"ref":         ref,
			"hydrate_cmd": hydrateCmd,
			"unset_cmd":   unsetCmd,
		})
	}
	return i18n.T(lang, "task-workspaces.local_objects_missing_partial", i18n.Args{
		"mode":        mode,
		"ref":         ref,
		"hydrate_cmd": hydrateCmd,
	})
}

func partialCloneModeSummary(info localPartialCloneInfo) string {
	var parts []string
	if info.Remote != "" && info.Remote != "origin" {
		parts = append(parts, "remote="+info.Remote)
	}
	if info.Promisor {
		parts = append(parts, "promisor=true")
	}
	if info.Filter != "" {
		parts = append(parts, "partialclonefilter="+info.Filter)
	}
	if len(parts) == 0 {
		return "promisor=true"
	}
	return strings.Join(parts, ", ")
}

func safeLocalTargetRef(r *taskworkspace.Instance) string {
	if r == nil {
		return "HEAD"
	}
	if name, ok := strings.CutPrefix(r.ResolvedRef, "refs/heads/"); ok && isSafeGitRefLabel(name) {
		return name
	}
	if name, ok := strings.CutPrefix(r.ResolvedRef, "refs/tags/"); ok && isSafeGitRefLabel(name) {
		return name
	}
	if r.Input.RequestedRef.Kind == "branch" || r.Input.RequestedRef.Kind == "tag" {
		name := strings.TrimPrefix(strings.TrimPrefix(r.Input.RequestedRef.Value, "refs/heads/"), "refs/tags/")
		if isSafeGitRefLabel(name) {
			return name
		}
	}
	return "HEAD"
}

func isSafeGitRefLabel(name string) bool {
	if name == "" || len(name) > 128 || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
		return false
	}
	if isRawHexOID(name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '-' || c == '/'
		if !ok {
			return false
		}
	}
	return true
}

func isSafeGitRemoteName(name string) bool {
	if name == "" || len(name) > 64 || strings.HasPrefix(name, "-") || strings.Contains(name, "..") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func isRawHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// safePartialCloneFilter echoes only bounded, OID-free partial clone filter specs
// (blob:none, tree:<n>, blob:limit=<size>) and collapses arbitrary or OID-bearing specs.
func safePartialCloneFilter(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	low := strings.ToLower(v)
	if low == "blob:none" {
		return low
	}
	if rest, ok := strings.CutPrefix(low, "tree:"); ok && isASCIIUnsignedInt(rest) && len(rest) <= 6 {
		return low
	}
	if rest, ok := strings.CutPrefix(low, "blob:limit="); ok && len(rest) > 0 && len(rest) <= 12 {
		num := rest
		if last := rest[len(rest)-1]; last == 'k' || last == 'm' || last == 'g' {
			num = rest[:len(rest)-1]
		}
		if isASCIIUnsignedInt(num) {
			return low
		}
	}
	return "configured"
}

func isASCIIUnsignedInt(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '_' || c == '.' || c == '/' || c == ':' || c == '@' || c == '%' || c == '+' || c == '=' || c == ',' || c == '-'
		if !ok {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
