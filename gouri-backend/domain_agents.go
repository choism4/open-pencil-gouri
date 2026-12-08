package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/choism4/gouri/pkg/ipc"
)

var knownAgentExecutables = []string{
	"claude",
	"claude-agent-acp",
	"codex",
	"codex-acp",
	"gemini",
	"agy",
	"cursor-agent",
	"grok",
	"openpencil-mcp-http",
	"openpencil-harness",
	"npm",
	"bun",
}

var companionPackages = [][2]string{
	{"openpencil-mcp-http", "@open-pencil/mcp"},
	{"openpencil-harness", "@open-pencil/harness"},
}

type AgentLookup struct {
	Executables       map[string]*string `json:"executables"`
	Versions          map[string]*string `json:"versions"`
	NpmGlobalWritable *bool              `json:"npmGlobalWritable"`
	SearchPath        string             `json:"searchPath"`
}

type McpLookup struct {
	Available bool     `json:"available"`
	Path      *string  `json:"path"`
	Searched  []string `json:"searched"`
}

type SkillFolder struct {
	Name      string   `json:"name"`
	Path      string   `json:"path"`
	SkillFile string   `json:"skillFile"`
	Files     []string `json:"files"`
}

type AgentsState struct {
	appDataDir string
}

func NewAgentsState(appDataDir string) *AgentsState {
	return &AgentsState{appDataDir: appDataDir}
}

func (a *AgentsState) RegisterHandlers(r *ipc.Router) {
	r.Bind("agent_lookup", a.handleAgentLookup)
	r.Bind("agent_workspace", a.handleAgentWorkspace)
	r.Bind("mcp_lookup", a.handleMCPLookup)
	r.Bind("skill_folders", a.handleSkillFolders)
	r.Bind("project_skill_folders", a.handleProjectSkillFolders)
	r.Bind("skill_folder_file", a.handleSkillFolderFile)
}

func candidatePathDirs() []string {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs,
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".volta", "bin"),
			filepath.Join(home, "n", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
		)
	}
	switch runtime.GOOS {
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/opt/local/bin")
	case "linux":
		dirs = append(dirs, "/usr/local/bin", "/home/linuxbrew/.linuxbrew/bin")
	case "windows":
		if appData := os.Getenv("APPDATA"); appData != "" {
			dirs = append(dirs, filepath.Join(appData, "npm"))
		}
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			dirs = append(dirs, filepath.Join(localAppData, "Programs"))
		}
	}
	return dirs
}

func augmentSearchPath(current string) string {
	entries := filepath.SplitList(current)
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		seen[e] = true
	}
	for _, cand := range candidatePathDirs() {
		if seen[cand] {
			continue
		}
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			entries = append(entries, cand)
			seen[cand] = true
		}
	}
	return strings.Join(entries, string(os.PathListSeparator))
}

func lookPathIn(name, searchPath string) string {
	var exts []string
	if runtime.GOOS == "windows" {
		exts = []string{"", ".exe", ".cmd", ".bat", ".com"}
		if pathext := os.Getenv("PATHEXT"); pathext != "" {
			exts = []string{""}
			for _, ext := range strings.Split(pathext, ";") {
				ext = strings.ToLower(strings.TrimSpace(ext))
				if ext != "" {
					exts = append(exts, ext)
				}
			}
		}
	} else {
		exts = []string{""}
	}
	for _, dir := range filepath.SplitList(searchPath) {
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			p := filepath.Join(dir, name+ext)
			fi, err := os.Stat(p)
			if err != nil || fi.IsDir() {
				continue
			}
			if runtime.GOOS == "windows" || fi.Mode()&0o111 != 0 {
				return p
			}
		}
	}
	return ""
}

func runWithTimeout(exe string, args []string, searchPath string, timeout time.Duration) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(os.Environ(), "PATH="+searchPath)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

func parseVersionLine(out string) *string {
	line := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	parts := strings.Split(strings.SplitN(line, "-", 2)[0], ".")
	if len(parts) != 3 {
		return nil
	}
	for _, p := range parts {
		if p == "" {
			return nil
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return nil
			}
		}
	}
	return &line
}

func probeDirWritable(dir string) bool {
	probe := filepath.Join(dir, fmt.Sprintf(".openpencil-write-check-%d", os.Getpid()))
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(probe)
	return true
}

func nearestExistingDir(p string) string {
	cur := filepath.Clean(p)
	for {
		if fi, err := os.Stat(cur); err == nil && fi.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func (a *AgentsState) handleAgentLookup(_ context.Context, _ json.RawMessage) (any, error) {
	searchPath := augmentSearchPath(os.Getenv("PATH"))
	exes := make(map[string]*string, len(knownAgentExecutables))
	for _, name := range knownAgentExecutables {
		if found := lookPathIn(name, searchPath); found != "" {
			p := found
			exes[name] = &p
		} else {
			exes[name] = nil
		}
	}
	versions := make(map[string]*string, len(companionPackages))
	for _, pair := range companionPackages {
		cmdName, pkgName := pair[0], pair[1]
		if exe := exes[cmdName]; exe != nil {
			if out, ok := runWithTimeout(*exe, []string{"--version", "--help"}, searchPath, 5*time.Second); ok {
				versions[pkgName] = parseVersionLine(out)
				continue
			}
		}
		versions[pkgName] = nil
	}
	var npmWritable *bool
	if npmExe := exes["npm"]; npmExe != nil {
		if out, ok := runWithTimeout(*npmExe, []string{"prefix", "--global"}, searchPath, 5*time.Second); ok {
			prefix := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
			if prefix != "" {
				pkgDir := filepath.Join(prefix, "lib", "node_modules")
				if existing := nearestExistingDir(pkgDir); existing != "" {
					w := probeDirWritable(existing)
					npmWritable = &w
				}
			}
		}
	}
	return AgentLookup{
		Executables:       exes,
		Versions:          versions,
		NpmGlobalWritable: npmWritable,
		SearchPath:        searchPath,
	}, nil
}

func (a *AgentsState) workspaceDir() (string, error) {
	dir := filepath.Join(a.appDataDir, "agent-workspace")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("Could not create the agent workspace: %w", err)
	}
	return dir, nil
}

func (a *AgentsState) handleAgentWorkspace(_ context.Context, _ json.RawMessage) (any, error) {
	return a.workspaceDir()
}

func (a *AgentsState) handleMCPLookup(_ context.Context, _ json.RawMessage) (any, error) {
	searchPath := augmentSearchPath(os.Getenv("PATH"))
	found := lookPathIn("openpencil-mcp-http", searchPath)
	var pathPtr *string
	searched := make([]string, 0, 12)
	seen := make(map[string]bool)
	addDir := func(d string) {
		if d != "" && !seen[d] && len(searched) < 12 {
			seen[d] = true
			searched = append(searched, d)
		}
	}
	if found != "" {
		p := found
		pathPtr = &p
		addDir(filepath.Dir(found))
	}
	for _, d := range candidatePathDirs() {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			addDir(d)
		}
	}
	return McpLookup{
		Available: found != "",
		Path:      pathPtr,
		Searched:  searched,
	}, nil
}

const (
	skillFileName      = "SKILL.md"
	maxSkillFileBytes  = 256 * 1024
	maxSkillAssetBytes = 1024 * 1024
	maxListedFiles     = 200
	maxSkillDepth      = 4
)

func isSkillsRoot(root string) bool {
	clean := filepath.Clean(root)
	if filepath.Base(clean) != "skills" {
		return false
	}
	parent := filepath.Base(filepath.Dir(clean))
	return parent == ".agents" || parent == ".claude"
}

func isListedSkillName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && name != "node_modules"
}

func insideSkillDir(skillReal, candidate string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	resolved = filepath.Clean(resolved)
	if resolved == skillReal || strings.HasPrefix(resolved, skillReal+string(os.PathSeparator)) {
		return resolved, true
	}
	return "", false
}

func readBoundedText(path string, limit int64) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", errors.New("The file cannot be read.")
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("The path is not a file.")
	}
	if fi.Size() > limit {
		return "", fmt.Errorf("The file is larger than %d KB.", limit/1024)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("The file cannot be read.")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", errors.New("The file cannot be read.")
	}
	if int64(len(data)) > limit {
		return "", fmt.Errorf("The file is larger than %d KB.", limit/1024)
	}
	if !utf8.Valid(data) {
		return "", errors.New("The file is not text.")
	}
	return string(data), nil
}

func listSkillFiles(skillReal, dir, prefix string, depth int, files *[]string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		if len(*files) >= maxListedFiles {
			return
		}
		name := e.Name()
		if !isListedSkillName(name) || (depth == 0 && name == skillFileName) {
			continue
		}
		rel := name
		if prefix != "" {
			rel = prefix + "/" + name
		}
		resolved, ok := insideSkillDir(skillReal, filepath.Join(dir, name))
		if !ok {
			continue
		}
		fi, err := os.Stat(resolved)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			if depth+1 < maxSkillDepth {
				listSkillFiles(skillReal, resolved, rel, depth+1, files)
			}
		} else if fi.Mode().IsRegular() {
			*files = append(*files, rel)
		}
	}
}

func readSkillFolders(root string) []SkillFolder {
	if !isSkillsRoot(root) {
		return []SkillFolder{}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return []SkillFolder{}
	}
	folders := make([]SkillFolder, 0)
	for _, e := range entries {
		name := e.Name()
		if !isListedSkillName(name) {
			continue
		}
		dir := filepath.Join(root, name)
		skillReal, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		skillReal = filepath.Clean(skillReal)
		skillPath, ok := insideSkillDir(skillReal, filepath.Join(skillReal, skillFileName))
		if !ok {
			continue
		}
		content, err := readBoundedText(skillPath, maxSkillFileBytes)
		if err != nil {
			continue
		}
		files := make([]string, 0)
		listSkillFiles(skillReal, skillReal, "", 0, &files)
		folders = append(folders, SkillFolder{
			Name:      name,
			Path:      dir,
			SkillFile: content,
			Files:     files,
		})
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].Name < folders[j].Name })
	return folders
}

func projectSkillRoots(dir, home string) []string {
	roots := make([]string, 0)
	if !filepath.IsAbs(dir) {
		return roots
	}
	cur := filepath.Clean(dir)
	cleanHome := ""
	if home != "" {
		cleanHome = filepath.Clean(home)
	}
	for {
		if (cleanHome != "" && cur == cleanHome) || filepath.Dir(cur) == cur {
			break
		}
		for _, agent := range []string{".agents", ".claude"} {
			r := filepath.Join(cur, agent, "skills")
			if fi, err := os.Stat(r); err == nil && fi.IsDir() {
				roots = append(roots, r)
			}
		}
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			break
		}
		cur = filepath.Dir(cur)
	}
	return roots
}

func readSkillFolderFile(dir, relPath string) (string, error) {
	if relPath == "" || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("%q is not a file in the skill.", relPath)
	}
	for _, seg := range strings.FieldsFunc(relPath, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." || !isListedSkillName(seg) {
			return "", fmt.Errorf("%q is not a file in the skill.", relPath)
		}
	}
	if !isSkillsRoot(filepath.Dir(filepath.Clean(dir))) {
		return "", errors.New("The folder is not a skill.")
	}
	if fi, err := os.Stat(filepath.Join(dir, skillFileName)); err != nil || !fi.Mode().IsRegular() {
		return "", errors.New("The folder is not a skill.")
	}
	skillReal, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", errors.New("The folder is not a skill.")
	}
	target, ok := insideSkillDir(filepath.Clean(skillReal), filepath.Join(skillReal, relPath))
	if !ok {
		return "", fmt.Errorf("%q is not a file in the skill.", relPath)
	}
	return readBoundedText(target, maxSkillAssetBytes)
}

func (a *AgentsState) handleSkillFolders(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Root string `json:"root"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	return readSkillFolders(args.Root), nil
}

func (a *AgentsState) handleProjectSkillFolders(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Dir string `json:"dir"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	return projectSkillRoots(args.Dir, home), nil
}

func (a *AgentsState) handleSkillFolderFile(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Dir  string `json:"dir"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	return readSkillFolderFile(args.Dir, args.Path)
}
