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
			baseDeps, _ = parseDependenciesByFile(spec, mp, baseFile.Content)
		}
		// A manifest that is gone at the tip cannot add dependencies. A
		// manifest that exists at the tip but cannot be read or parsed must
		// hold the candidate (F03): fail closed, never skip.
		tipEntry, lsErr := runSafeGit(ctx, defaultGitTimeout, repoDir, "ls-tree", "-z", tipSHA, "--", mp)
		if lsErr != nil {
			return nil, fmt.Errorf("check manifest %q at tip: %w", mp, lsErr)
		}
		if strings.TrimSpace(string(tipEntry)) == "" {
			continue // Manifest deleted
		}
		tipFile, tErr := ReadFile(ctx, repoDir, tipSHA, mp, MaxContextBytes)
		if tErr != nil {
			held = append(held, unparseableManifestChange(spec, mp, tErr))
			continue
		}
		tipDeps, pErr := parseDependenciesByFile(spec, mp, tipFile.Content)
		if pErr != nil {
			held = append(held, unparseableManifestChange(spec, mp, pErr))
			continue
		}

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

// DependencyApprovalKey derives the Owner-approval key for one held change
// (F24a): the canonical name, the approval scope and, for scope "major", the
// major version an approval would cover. Only an added or major-upgraded
// dependency whose new spec is a plain semver range confined to one major
// (majorScopedSpec) gets scope "major" (ok
// true); every other change (alias, URL, path, dist tag, unpinned, a
// requirements option line, an unparseable manifest) gets scope "candidate"
// with ok false and no major, so its approval binds to that held candidate
// only and never releases a later run. The derivation reuses the gate's own
// classification (canonicalDepKey, isPlainSemverRange, parseMajorInt), so an
// approval covers exactly the versions the gate treats as that major.
func DependencyApprovalKey(change DependencyChange) (name, scope string, major int, ok bool) {
	name = canonicalDepKey(change.Ecosystem, change.Name)
	if change.ChangeKind != "added" && change.ChangeKind != "major_upgrade" {
		return name, "candidate", 0, false
	}
	if !isPlainSemverRange(change.Version) || !majorScopedSpec(change.Version) {
		return name, "candidate", 0, false
	}
	major, ok = parseMajorInt(change.Version)
	if !ok {
		return name, "candidate", 0, false
	}
	return name, "major", major, true
}

// majorScopedSpec reports whether a plain semver spec keeps its range inside
// one major version: no operator, or one of v, ^, ~, ~>, =, ==, ~=. Open
// specs (>=, >, !=, <, <=) can resolve across majors, and a wildcard major
// (x.2) names no major at all; both get candidate scope only. The first
// character after the prefix must be a real digit.
func majorScopedSpec(spec string) bool {
	v := strings.TrimSpace(spec)
	for _, prefix := range []string{"~>", "==", "~=", "^", "~", "="} {
		if strings.HasPrefix(v, prefix) {
			v = strings.TrimSpace(strings.TrimPrefix(v, prefix))
			break
		}
	}
	v = strings.TrimPrefix(v, "v")
	return v != "" && v[0] >= '0' && v[0] <= '9'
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

// plainSemverRangeRE accepts plain version and range specs: optional range
// operator (^ ~ = == >= <= > < !=), optional v prefix, 1 to 3 numeric or
// wildcard segments, optional prerelease/build suffix. Anything else (aliases
// such as npm:evil@4.0.0, git+https:// and file: URLs, dist tags, inline
// tables, unpinned sources) is not a plain semver range and must hold.
var plainSemverRangeRE = regexp.MustCompile(`^[~^=><!]{0,2}v?(\d+|[xX*])(\.(\d+|[xX*])){0,2}([-+][0-9A-Za-z.+-]*)?$`)

func isPlainSemverRange(spec string) bool {
	return plainSemverRangeRE.MatchString(strings.TrimSpace(spec))
}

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
	// A spec the gate cannot classify as a plain semver range (alias, URL,
	// path, dist tag, unpinned) is never treated as same-major (F03).
	if !isPlainSemverRange(oldVer) || !isPlainSemverRange(newVer) {
		return false
	}
	m1, ok1 := parseMajorInt(oldVer)
	m2, ok2 := parseMajorInt(newVer)
	if !ok1 || !ok2 {
		return false
	}
	return m1 == m2
}

// unparseableManifestChange builds the hold packet for a manifest that changed
// at the tip but the gate cannot read or parse (F03): the candidate is held
// for Owner review instead of passing silently.
func unparseableManifestChange(spec ManifestSpec, manifestPath string, cause error) DependencyChange {
	return DependencyChange{
		Ecosystem:    spec.Ecosystem,
		Name:         manifestPath,
		Version:      "",
		ChangeKind:   "unparseable_manifest",
		ManifestPath: manifestPath,
		UsedFor:      "manifest changed at tip but the dependency gate cannot verify it: " + cause.Error(),
	}
}

// parseDependenciesByFile returns the declared dependencies of one manifest.
// An error means the manifest could not be parsed; callers must hold the
// candidate on an unparseable tip manifest (F03), never treat it as empty.
func parseDependenciesByFile(spec ManifestSpec, filePath, content string) (map[string]string, error) {
	base := strings.ToLower(path.Base(filePath))
	switch {
	case base == "go.mod":
		return parseGoMod(content), nil
	case base == "go.sum":
		return parseGoSum(content), nil
	case base == "package.json":
		return parsePackageJSON(base, content)
	case base == "package-lock.json" || base == "npm-shrinkwrap.json":
		return parsePackageLockJSON(base, content)
	case strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt"):
		return parseRequirementsTxt(content), nil
	case strings.HasSuffix(base, ".csproj"):
		return parseCsproj(base, content)
	case base == "cargo.toml":
		return parseCargoToml(content), nil
	default:
		_ = spec
		return parseGenericDeps(content), nil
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

func parsePackageJSON(base, content string) (map[string]string, error) {
	var parsed struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return nil, fmt.Errorf("manifest %q is not valid JSON: %v", base, err)
	}
	out := map[string]string{}
	for _, m := range []map[string]string{parsed.OptionalDependencies, parsed.PeerDependencies, parsed.DevDependencies, parsed.Dependencies} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out, nil
}

func parsePackageLockJSON(base, content string) (map[string]string, error) {
	var parsed struct {
		Packages map[string]struct {
			Version string `json:"version"`
		} `json:"packages"`
		Dependencies map[string]struct {
			Version string `json:"version"`
		} `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return nil, fmt.Errorf("manifest %q is not valid JSON: %v", base, err)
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
	return out, nil
}

// reqLineRE matches a requirement name plus an optional PEP 508 operator and
// version. The operator list is ordered longest-first so === wins over ==.
var reqLineRE = regexp.MustCompile(`^([A-Za-z0-9._-]+)(?:\[[^\]]+\])?\s*(?:(===|==|~=|!=|>=|<=|>|<)\s*([^\s;#]+))?`)

func parseRequirementsTxt(content string) map[string]string {
	out := map[string]string{}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Option lines (-e, --extra-index-url, -r, ...) add install sources.
		// Record them so a new or changed line holds for Owner review (F03).
		if strings.HasPrefix(line, "-") {
			out[requirementOptionKey(line)] = ""
			continue
		}
		if semi := strings.IndexByte(line, ';'); semi >= 0 {
			line = strings.TrimSpace(line[:semi])
		}
		m := reqLineRE.FindStringSubmatch(line)
		if len(m) >= 2 {
			// Keep the operator: dropping it would turn an open spec
			// (requests>=2.0) into a plain version and give it major
			// approval scope it must not have (F24a).
			ver := strings.TrimSpace(m[2] + m[3])
			if ver == "" {
				ver = "unpinned"
			}
			out[m[1]] = ver
		}
	}
	return out
}

// requirementOptionKey normalises a requirements option line (trimmed, single
// spaces, trailing comment dropped) so the same option at base and tip maps
// to the same dependency key.
func requirementOptionKey(line string) string {
	if hash := strings.Index(line, " #"); hash >= 0 {
		line = line[:hash]
	}
	return "option: " + strings.Join(strings.Fields(line), " ")
}

func parseCsproj(base, content string) (map[string]string, error) {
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
		return nil, fmt.Errorf("manifest %q is not valid XML: %v", base, err)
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
	return out, nil
}

var cargoDepRoots = map[string]bool{"dependencies": true, "dev-dependencies": true, "build-dependencies": true}

// cargoDepSection reports whether a TOML section declares dependencies:
// dependencies, dev-dependencies, build-dependencies, and their target.*
// and workspace.* variants (F03: every Cargo dependency table is parsed).
func cargoDepSection(sec string) bool {
	segs := strings.Split(sec, ".")
	if cargoDepRoots[segs[len(segs)-1]] {
		return true
	}
	return len(segs) >= 2 && cargoDepRoots[segs[len(segs)-2]]
}

// cargoPerDepTable returns the dependency name when the section is a
// [dependencies.<name>] style per-dependency table.
func cargoPerDepTable(sec string) (string, bool) {
	segs := strings.Split(sec, ".")
	if len(segs) >= 2 && cargoDepRoots[segs[len(segs)-2]] {
		return segs[len(segs)-1], true
	}
	return "", false
}

var cargoInlineVersionRE = regexp.MustCompile(`version\s*=\s*"([^"]*)"`)

// cargoInlineVersion pulls the version out of an inline table
// ({ version = "1.2", features = [...] }); a non-version inline table
// (git, path) keeps its raw value so the plain-semver check holds it.
func cargoInlineVersion(v string) string {
	if strings.HasPrefix(v, "{") {
		if m := cargoInlineVersionRE.FindStringSubmatch(v); m != nil {
			return m[1]
		}
	}
	return v
}

// cargoTableVersion picks the spec for a [dependencies.<name>] table: a git
// or path source wins over version because a source change must hold.
func cargoTableVersion(a map[string]string) string {
	if a["git"] != "" {
		return a["git"]
	}
	if a["path"] != "" {
		return a["path"]
	}
	return a["version"]
}

// tomlValue trims a quoted string or a trailing comment from a TOML value.
func tomlValue(v string) string {
	if strings.HasPrefix(v, `"`) {
		if end := strings.Index(v[1:], `"`); end >= 0 {
			return v[1 : 1+end]
		}
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

func parseCargoToml(content string) map[string]string {
	out := map[string]string{}
	perDepAttrs := map[string]map[string]string{}
	sec := ""
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec = strings.ToLower(strings.Trim(line, "[] "))
			continue
		}
		if !cargoDepSection(sec) {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.Trim(strings.TrimSpace(k), `"`)
		v = tomlValue(strings.TrimSpace(v))
		if dep, isPerDepTable := cargoPerDepTable(sec); isPerDepTable {
			if a := perDepAttrs[dep]; a == nil {
				perDepAttrs[dep] = map[string]string{k: v}
			} else {
				a[k] = v
			}
			continue
		}
		if k == "" || v == "" {
			continue
		}
		out[k] = cargoInlineVersion(v)
	}
	for dep, a := range perDepAttrs {
		out[dep] = cargoTableVersion(a)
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
