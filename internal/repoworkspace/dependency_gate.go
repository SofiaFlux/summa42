package repoworkspace

import (
	"context"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

//go:embed dependency_manifests.json
var embeddedDependencyManifests []byte

// ManifestSpec classifies a dependency manifest or lockfile pattern loaded from JSON data.
type ManifestSpec struct {
	Pattern   string `json:"pattern"`
	Ecosystem string `json:"ecosystem"`
	Role      string `json:"role"` // "manifest" or "lockfile"
}

var dependencyManifestSpecs = mustLoadDependencyManifestSpecs()

func mustLoadDependencyManifestSpecs() []ManifestSpec {
	var specs []ManifestSpec
	if err := json.Unmarshal(embeddedDependencyManifests, &specs); err != nil {
		panic(fmt.Sprintf("invalid embedded dependency_manifests.json: %v", err))
	}
	return specs
}

// LookupDependencyManifest matches a repository-relative path against known manifest/lockfile patterns.
func LookupDependencyManifest(relPath string) (ManifestSpec, bool) {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/"))
	low := strings.ToLower(base)
	for _, spec := range dependencyManifestSpecs {
		matched, err := path.Match(strings.ToLower(spec.Pattern), low)
		if err == nil && matched {
			return spec, true
		}
	}
	return ManifestSpec{}, false
}

// DependencyChange describes one added or major-upgraded dependency requiring Owner review.
type DependencyChange struct {
	Ecosystem       string `json:"ecosystem"`
	Name            string `json:"name"`
	Version         string `json:"version"`
	PreviousVersion string `json:"previous_version,omitempty"`
	ChangeKind      string `json:"change_kind"` // "added" or "major_upgrade"
	ManifestPath    string `json:"manifest_path"`
	UsedFor         string `json:"used_for"`
}

// AnalyzeDependencyChanges inspects changed files between baseSHA and tipSHA in repoDir.
// Adding a new dependency or bumping across major versions returns a DependencyChange per entry;
// updating an existing dependency inside the same major version returns no held changes.
func AnalyzeDependencyChanges(ctx context.Context, repoDir, baseSHA, tipSHA string) ([]DependencyChange, error) {
	if !FullCommit(baseSHA) || !FullCommit(tipSHA) {
		return nil, errors.New("AnalyzeDependencyChanges requires full base and tip commits")
	}
	rawNames, err := runSafeGit(ctx, defaultGitTimeout, repoDir, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", baseSHA, tipSHA, "--")
	if err != nil {
		return nil, fmt.Errorf("list changed files for dependency gate: %w", err)
	}
	trimmed := strings.TrimSuffix(string(rawNames), "\x00")
	if trimmed == "" {
		return nil, nil
	}

	var manifestPaths, nonManifestPaths []string
	specsByPath := map[string]ManifestSpec{}
	for _, p := range strings.Split(trimmed, "\x00") {
		if spec, ok := LookupDependencyManifest(p); ok {
			manifestPaths = append(manifestPaths, p)
			specsByPath[p] = spec
		} else {
			nonManifestPaths = append(nonManifestPaths, p)
		}
	}
	if len(manifestPaths) == 0 {
		return nil, nil
	}
	// Process manifests before lockfiles so manifest declarations take precedence over lockfiles.
	sort.Slice(manifestPaths, func(i, j int) bool {
		si, sj := specsByPath[manifestPaths[i]], specsByPath[manifestPaths[j]]
		if si.Role != sj.Role {
			return si.Role == "manifest"
		}
		return manifestPaths[i] < manifestPaths[j]
	})

	type seenKey struct {
		ecosystem string
		name      string
	}
	seen := map[seenKey]bool{}
	var held []DependencyChange

	for _, mp := range manifestPaths {
		spec := specsByPath[mp]
		baseDeps := map[string]string{}
		if baseFile, bErr := ReadFile(ctx, repoDir, baseSHA, mp, MaxContextBytes); bErr == nil {
			baseDeps = parseDependenciesByFile(spec, mp, baseFile.Content)
		}
		tipFile, tErr := ReadFile(ctx, repoDir, tipSHA, mp, MaxContextBytes)
		if tErr != nil {
			continue // Manifest deleted
		}
		tipDeps := parseDependenciesByFile(spec, mp, tipFile.Content)

		names := make([]string, 0, len(tipDeps))
		for name := range tipDeps {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			newVer := tipDeps[name]
			key := seenKey{ecosystem: spec.Ecosystem, name: canonicalDepKey(spec.Ecosystem, name)}
			if seen[key] {
				continue
			}
			oldVer, existed := lookupPrevVersion(spec.Ecosystem, baseDeps, name)
			if !existed {
				seen[key] = true
				held = append(held, DependencyChange{
					Ecosystem:    spec.Ecosystem,
					Name:         name,
					Version:      newVer,
					ChangeKind:   "added",
					ManifestPath: mp,
					UsedFor:      summarizeDiffUsage(ctx, repoDir, baseSHA, tipSHA, nonManifestPaths, name, mp),
				})
				continue
			}
			if !sameMajorVersion(oldVer, newVer) {
				seen[key] = true
				held = append(held, DependencyChange{
					Ecosystem:       spec.Ecosystem,
					Name:            name,
					Version:         newVer,
					PreviousVersion: oldVer,
					ChangeKind:      "major_upgrade",
					ManifestPath:    mp,
					UsedFor:         summarizeDiffUsage(ctx, repoDir, baseSHA, tipSHA, nonManifestPaths, name, mp),
				})
				continue
			}
			// Existing dependency updated inside the same major version -> allowed without hold.
			seen[key] = true
		}
	}
	return held, nil
}

func canonicalDepKey(ecosystem, name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	if ecosystem == "pypi" {
		low = strings.NewReplacer("-", "_", ".", "_").Replace(low)
	}
	return low
}

func lookupPrevVersion(ecosystem string, base map[string]string, name string) (string, bool) {
	if v, ok := base[name]; ok {
		return v, true
	}
	want := canonicalDepKey(ecosystem, name)
	for k, v := range base {
		if canonicalDepKey(ecosystem, k) == want {
			return v, true
		}
	}
	return "", false
}

var semverMajorRE = regexp.MustCompile(`v?(\d+)`)

func parseMajorInt(ver string) (int, bool) {
	v := strings.TrimSpace(ver)
	v = strings.TrimLeft(v, "^~>=<! ")
	m := semverMajorRE.FindStringSubmatch(v)
	if len(m) != 2 {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

func sameMajorVersion(oldVer, newVer string) bool {
	if strings.TrimSpace(oldVer) == strings.TrimSpace(newVer) {
		return true
	}
	m1, ok1 := parseMajorInt(oldVer)
	m2, ok2 := parseMajorInt(newVer)
	if !ok1 || !ok2 {
		return false
	}
	return m1 == m2
}

func parseDependenciesByFile(spec ManifestSpec, filePath, content string) map[string]string {
	base := strings.ToLower(path.Base(filePath))
	switch {
	case base == "go.mod":
		return parseGoMod(content)
	case base == "go.sum":
		return parseGoSum(content)
	case base == "package.json":
		return parsePackageJSON(content)
	case base == "package-lock.json" || base == "npm-shrinkwrap.json":
		return parsePackageLockJSON(content)
	case strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt"):
		return parseRequirementsTxt(content)
	case strings.HasSuffix(base, ".csproj"):
		return parseCsproj(content)
	case base == "cargo.toml":
		return parseCargoToml(content)
	default:
		_ = spec
		return parseGenericDeps(content)
	}
}

func parseGoMod(content string) map[string]string {
	out := map[string]string{}
	inRequire := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "require (") || line == "require(" {
			inRequire = true
			continue
		}
		if inRequire {
			if line == ")" {
				inRequire = false
				continue
			}
			if fields := strings.Fields(line); len(fields) >= 2 {
				out[fields[0]] = fields[1]
			}
			continue
		}
		if strings.HasPrefix(line, "require ") {
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				out[fields[0]] = fields[1]
			}
		}
	}
	return out
}

func parseGoSum(content string) map[string]string {
	out := map[string]string{}
	for _, rawLine := range strings.Split(content, "\n") {
		fields := strings.Fields(rawLine)
		if len(fields) >= 2 {
			ver := strings.TrimSuffix(fields[1], "/go.mod")
			out[fields[0]] = ver
		}
	}
	return out
}

func parsePackageJSON(content string) map[string]string {
	var parsed struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return map[string]string{}
	}
	out := map[string]string{}
	for _, m := range []map[string]string{parsed.OptionalDependencies, parsed.PeerDependencies, parsed.DevDependencies, parsed.Dependencies} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func parsePackageLockJSON(content string) map[string]string {
	var parsed struct {
		Packages map[string]struct {
			Version string `json:"version"`
		} `json:"packages"`
		Dependencies map[string]struct {
			Version string `json:"version"`
		} `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return map[string]string{}
	}
	out := map[string]string{}
	for k, v := range parsed.Dependencies {
		if v.Version != "" {
			out[k] = v.Version
		}
	}
	for k, v := range parsed.Packages {
		if trimmed := strings.TrimPrefix(k, "node_modules/"); trimmed != "" && k != "" && v.Version != "" {
			out[trimmed] = v.Version
		}
	}
	return out
}

var reqLineRE = regexp.MustCompile(`^([A-Za-z0-9._-]+)(?:\[[^\]]+\])?\s*(?:(===|==|~=,>=|<=|>|<)\s*([^\s;#]+))?`)

func parseRequirementsTxt(content string) map[string]string {
	out := map[string]string{}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
			continue
		}
		if semi := strings.IndexByte(line, ';'); semi >= 0 {
			line = strings.TrimSpace(line[:semi])
		}
		m := reqLineRE.FindStringSubmatch(line)
		if len(m) >= 2 {
			ver := strings.TrimSpace(m[3])
			if ver == "" {
				ver = "unpinned"
			}
			out[m[1]] = ver
		}
	}
	return out
}

func parseCsproj(content string) map[string]string {
	type pkgRef struct {
		Include   string `xml:"Include,attr"`
		Update    string `xml:"Update,attr"`
		Version   string `xml:"Version,attr"`
		VersionEl string `xml:"Version"`
	}
	type itemGroup struct {
		PackageReferences []pkgRef `xml:"PackageReference"`
	}
	type projectXML struct {
		ItemGroups []itemGroup `xml:"ItemGroup"`
	}
	var doc projectXML
	if err := xml.Unmarshal([]byte(content), &doc); err != nil {
		return map[string]string{}
	}
	out := map[string]string{}
	for _, ig := range doc.ItemGroups {
		for _, pr := range ig.PackageReferences {
			name := strings.TrimSpace(pr.Include)
			if name == "" {
				name = strings.TrimSpace(pr.Update)
			}
			ver := strings.TrimSpace(pr.Version)
			if ver == "" {
				ver = strings.TrimSpace(pr.VersionEl)
			}
			if name != "" {
				out[name] = ver
			}
		}
	}
	return out
}

func parseCargoToml(content string) map[string]string {
	out := map[string]string{}
	inDeps := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.ToLower(strings.Trim(line, "[] "))
			inDeps = sec == "dependencies" || strings.HasSuffix(sec, ".dependencies")
			continue
		}
		if inDeps {
			if k, v, ok := strings.Cut(line, "="); ok {
				out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
	}
	return out
}

func parseGenericDeps(content string) map[string]string {
	out := map[string]string{}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out[line] = line
	}
	return out
}

func summarizeDiffUsage(ctx context.Context, repoDir, baseSHA, tipSHA string, nonManifestPaths []string, depName, manifestPath string) string {
	if len(nonManifestPaths) == 0 {
		return fmt.Sprintf("declared in %s (no source diff files reference it yet)", manifestPath)
	}
	needleFull := strings.ToLower(depName)
	needleShort := strings.ToLower(path.Base(depName))
	var snippets []string
	for _, p := range nonManifestPaths {
		rawDiff, err := runSafeGit(ctx, defaultGitTimeout, repoDir, "diff", "--no-ext-diff", "-U0", baseSHA, tipSHA, "--", p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(rawDiff), "\n") {
			if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
				continue
			}
			body := strings.TrimSpace(line[1:])
			low := strings.ToLower(body)
			if strings.Contains(low, needleFull) || (needleShort != "" && strings.Contains(low, needleShort)) {
				if len(body) > 120 {
					body = body[:120]
				}
				snippets = append(snippets, fmt.Sprintf("%s: %s", p, body))
				if len(snippets) >= 3 {
					return strings.Join(snippets, "; ")
				}
			}
		}
	}
	if len(snippets) > 0 {
		return strings.Join(snippets, "; ")
	}
	return fmt.Sprintf("declared in %s alongside edits in %s", manifestPath, strings.Join(nonManifestPaths, ", "))
}
