package kubernetes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/kubectl/pkg/scheme"
	yamlWriter "sigs.k8s.io/yaml"
)

// drift.go renders a human-readable diff between a desired manifest and the
// live manifest as a YAML subtree containing only the paths that differ.
//
// This is the visibility layer that replaces opaque sha256 fingerprints in
// yaml_incluster / live_manifest_incluster. The fingerprint approach made
// drift detection work but hid which fields actually changed; the YAML
// output mirrors `kubectl diff` semantics so the plan diff itself tells
// the user what's drifted without TRACE-level logging.
//
// The function is pure: no API calls, no global state. Callers pass two
// unstructured maps and get back a YAML string (empty when in sync).

// ShowMode controls how drifted leaf values are rendered. The default is
// ShowNone: paths are visible but values are not.
type ShowMode string

const (
	// ShowNone renders each drifted leaf as the literal marker `<drift>`.
	// Safe default: paths only, no values.
	ShowNone ShowMode = "none"

	// ShowHash renders each drifted leaf as `<was:HASH now:HASH>` with
	// 8-char sha256 prefixes. Confirms a value changed without showing
	// it. Useful for sensitive workloads where the value itself is
	// confidential but the fact of the change is not.
	ShowHash ShowMode = "hash"

	// ShowFull renders each drifted leaf as `<was: V1, now: V2>` with
	// the actual before / after values. Parity with `kubectl diff`.
	// Secret kinds, ignore_fields paths, and mask_paths globs still
	// mask their leaves regardless of mode.
	ShowFull ShowMode = "full"
)

// driftMarker is the literal string used for drifted leaves under ShowNone
// and for any leaf that gets force-masked (Secret data, mask_paths). It is
// not a valid Kubernetes value, so accidentally round-tripping the drift
// YAML through `kubectl apply` would surface a clear error rather than a
// silent corruption.
const driftMarker = "<drift>"

// sensitiveDriftMarker is used at masked leaves to make it clear to the
// reader that the value is hidden by policy, not by mode. The path is
// still visible.
const sensitiveDriftMarker = "<drift sensitive>"

// missingMarker is rendered at array indices that exist in desired but
// not in live (or vice versa).
const missingMarker = "<missing>"

// DriftOptions configures the rendering. Zero value is valid:
// ShowMode defaults to ShowNone; the empty Kind/APIVersion skips Secret
// auto-masking; nil slices add no extra exclusions / masks.
type DriftOptions struct {
	// IgnoreFields lists dot-paths that are excluded from the comparison
	// entirely. Matches the legacy ignore_fields semantics: an entry
	// "spec.x" excludes spec.x and every descendant.
	IgnoreFields []string

	// MaskPaths lists glob-paths whose leaves render as a sensitive
	// marker regardless of ShowMode. Globs support `*` (one segment)
	// and `**` (zero or more segments). The path "spec.template.spec"
	// or the glob "**.password" both work.
	MaskPaths []string

	// ShowMode controls the leaf rendering for drifted, non-masked
	// values. Defaults to ShowNone.
	ShowMode ShowMode

	// Kind and APIVersion enable kind-aware auto-masking. When Kind ==
	// "Secret" and APIVersion == "v1", the paths `data.*` and
	// `stringData.*` are masked automatically.
	Kind       string
	APIVersion string

	// NullAsAbsent treats a desired null against a live map or list as absent
	// where apply leaves it alone (see nullIsNoop). Client engine only.
	NullAsAbsent bool

	// CanonicalQuantities lets a quantity match the apiserver's canonical
	// string (1 vs "1"). Client engine only, and core API groups only.
	CanonicalQuantities bool

	// ServerSideApply: apply ignores last-applied, so no null exemption may
	// rely on it.
	ServerSideApply bool

	// FieldManager is the server-side apply manager ("kubectl" if empty),
	// whose managedFields entry says which annotations a null map deletes.
	FieldManager string
}

// walkFlags carries the client-engine normalisations down the walk.
type walkFlags struct {
	nullAsAbsent bool
	quantities   bool
	mergePatch   bool // apply sends a JSON merge patch (CRDs)
	namespace    bool // v1 Namespace: the apiserver re-adds its name label
	// lastApplied is live's last-applied object, the three-way patch's
	// original. Nil under server-side apply or when live has none.
	lastApplied map[string]interface{}
	// ownedAnnotations are the keys a null annotations map would delete:
	// last-applied's under client-side apply, our manager's under SSA.
	ownedAnnotations map[string]bool
}

// lastAppliedAnnotation is where client-side apply stores the original.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// parseLastApplied returns live's last-applied object, or nil when it is
// missing or unparsable (no null is then a provable no-op).
func parseLastApplied(live map[string]interface{}) map[string]interface{} {
	meta, _ := live["metadata"].(map[string]interface{})
	ann, _ := meta["annotations"].(map[string]interface{})
	raw, _ := ann[lastAppliedAnnotation].(string)
	if raw == "" {
		return nil
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// nullInLastApplied reports whether last-applied holds path as an explicit
// null. Paths through a list never qualify: the merge patch replaces lists,
// and the map assertion below stops the walk at one.
func nullInLastApplied(lastApplied map[string]interface{}, path []string) bool {
	cur := lastApplied
	for i, seg := range path {
		v, ok := cur[seg]
		if !ok {
			return false
		}
		if i == len(path)-1 {
			return v == nil
		}
		if cur, ok = v.(map[string]interface{}); !ok {
			return false
		}
	}
	return false
}

// lastAppliedAnnotations returns the annotation keys last-applied recorded.
func lastAppliedAnnotations(lastApplied map[string]interface{}) map[string]bool {
	meta, _ := lastApplied["metadata"].(map[string]interface{})
	recorded, _ := meta["annotations"].(map[string]interface{})
	out := make(map[string]bool, len(recorded))
	for k := range recorded {
		out[k] = true
	}
	return out
}

// ssaRemovedKeys returns the keys under fieldsV1 path (e.g. "f:data") that a
// server-side apply omitting them deletes: owned by manager's Apply entry and
// by no other managedFields entry. An empty manager means "kubectl".
func ssaRemovedKeys(live map[string]interface{}, manager string, path ...string) map[string]bool {
	if manager == "" {
		manager = "kubectl"
	}
	meta, _ := live["metadata"].(map[string]interface{})
	entries, _ := meta["managedFields"].([]interface{})
	ours, others := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		entry, _ := e.(map[string]interface{})
		sub, _ := entry["subresource"].(string)
		target := others
		if entry["manager"] == manager && entry["operation"] == "Apply" && sub == "" {
			target = ours
		}
		fields, _ := entry["fieldsV1"].(map[string]interface{})
		for _, seg := range path {
			fields, _ = fields[seg].(map[string]interface{})
		}
		for k := range fields {
			if name, ok := strings.CutPrefix(k, "f:"); ok {
				target[name] = true
			}
		}
	}
	for k := range others {
		delete(ours, k)
	}
	return ours
}

// ownedAnnotationLive reports whether a key in owned is still in live, which
// a null annotations map would delete.
func ownedAnnotationLive(owned map[string]bool, live interface{}) bool {
	liveMap, _ := live.(map[string]interface{})
	for k := range owned {
		if _, ok := liveMap[k]; ok {
			return true
		}
	}
	return false
}

// namespaceNameLabel is the label the apiserver sets on every Namespace.
const namespaceNameLabel = "kubernetes.io/metadata.name"

// usesMergePatch mirrors kubectl's apply.Patcher: kinds its scheme does not
// know (CRDs) get a JSON merge patch, the rest a strategic merge patch.
func usesMergePatch(apiVersion, kind string) bool {
	if apiVersion == "" || kind == "" {
		return false
	}
	return !scheme.Scheme.Recognizes(schema.FromAPIVersionAndKind(apiVersion, kind))
}

// nullIsNoop reports whether a desired null against live map or list
// content leaves it in place on a client-side apply (measured, #402).
func nullIsNoop(live interface{}, path []string, flags walkFlags) bool {
	if len(path) == 2 && path[0] == "metadata" && path[1] == "annotations" {
		// Apply only deletes keys it owns (last-applied or managedFields),
		// and the client-side patch also writes last-applied into the map.
		return !ownedAnnotationLive(flags.ownedAnnotations, live)
	}
	if flags.mergePatch {
		// The merge patch sends null unless last-applied already has it.
		return nullInLastApplied(flags.lastApplied, path)
	}
	m, ok := live.(map[string]interface{})
	if !flags.namespace || !ok || len(path) != 2 || path[0] != "metadata" || path[1] != "labels" {
		return false
	}
	for k := range m {
		if k != namespaceNameLabel {
			return false
		}
	}
	return true
}

// coreQuantityGroups are the built-in API groups whose quantity fields
// quantityEqual knows; CRDs keep strict comparison (int-or-string fields).
var coreQuantityGroups = map[string]bool{"": true, "apps": true, "batch": true, "node.k8s.io": true}

// coreQuantityGroup reports whether apiVersion belongs to coreQuantityGroups.
func coreQuantityGroup(apiVersion string) bool {
	if apiVersion == "" {
		return false
	}
	group := ""
	if i := strings.Index(apiVersion, "/"); i >= 0 {
		group = apiVersion[:i]
	}
	return coreQuantityGroups[group]
}

// RenderDrift returns a YAML string containing only the paths under which
// desired and live differ, plus enough parent scaffolding to locate them.
// Returns the empty string when the two manifests agree on every relevant
// path. Behaviour is deterministic: map keys are sorted; array drift is
// reported by index.
//
// "Agree" means: trim-string-equal at the leaves, recursive descent at
// maps, index-aligned at slices. Fields present in live but absent from
// desired are ignored (they are usually server-side defaulting and
// controller injection). Fields present in desired but absent from live
// are reported as <missing>.
func RenderDrift(desired, live map[string]interface{}, opts DriftOptions) string {
	if desired == nil {
		desired = map[string]interface{}{}
	}
	if live == nil {
		live = map[string]interface{}{}
	}

	ignore := buildIgnoreSet(opts.IgnoreFields)
	masks := buildMaskGlobs(opts.MaskPaths, opts.Kind, opts.APIVersion)

	flags := walkFlags{
		nullAsAbsent: opts.NullAsAbsent,
		quantities:   opts.CanonicalQuantities && coreQuantityGroup(opts.APIVersion),
		mergePatch:   usesMergePatch(opts.APIVersion, opts.Kind),
		namespace:    opts.APIVersion == "v1" && opts.Kind == "Namespace",
	}
	if flags.nullAsAbsent && opts.ServerSideApply {
		flags.ownedAnnotations = ssaRemovedKeys(live, opts.FieldManager, "f:metadata", "f:annotations")
	} else if flags.nullAsAbsent {
		flags.lastApplied = parseLastApplied(live)
		flags.ownedAnnotations = lastAppliedAnnotations(flags.lastApplied)
	}
	tree, hasDrift := collectMapDrift(desired, live, nil, nil, ignore, masks, opts.ShowMode, flags)
	if !hasDrift {
		return ""
	}
	out, err := yamlWriter.Marshal(tree)
	if err != nil {
		// yamlWriter.Marshal on a tree of map[string]interface{} and
		// []interface{} with primitive leaves cannot fail in practice;
		// returning a sentinel rather than panicking keeps the
		// function pure.
		return fmt.Sprintf("# drift rendering failed: %v\n", err)
	}
	return string(out)
}

// collectMapDrift walks a map pair and returns the drift subtree plus a
// bool indicating whether anything drifted under this node. bare is path
// with list indices written as `N` instead of `[N]`, for ignore and mask
// matching.
func collectMapDrift(desired, live map[string]interface{}, path, bare []string, ignore ignoreSet, masks []maskGlob, mode ShowMode, flags walkFlags) (map[string]interface{}, bool) {
	result := map[string]interface{}{}
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	any := false
	for _, k := range keys {
		childPath := append(path, k) //nolint:gocritic // intentional non-aliasing per recursion
		childBare := append(bare, k) //nolint:gocritic // intentional non-aliasing per recursion
		if ignore.matches(childPath, childBare) {
			continue
		}
		dv := desired[k]
		var lv interface{}
		var hasInLive bool
		if live != nil {
			lv, hasInLive = live[k]
		}
		if !hasInLive {
			// Desired has it, live doesn't. This case is common and
			// rarely meaningful: the apiserver strips fields the
			// user provided but the kind doesn't accept
			// (metadata.namespace on cluster-scoped resources is
			// the classic offender, injected by override_namespace),
			// or the user just hasn't applied yet. The legacy v2
			// fingerprint treated this asymmetrically too: a
			// missing-in-live key did not contribute to the
			// fingerprint, so plans were no-ops in this case.
			// Reporting it as drift here triggers infinite update
			// loops (each refresh sees drift, plan wants an update,
			// apply doesn't change live, next refresh sees drift
			// again). Server-side drift_engine sidesteps this
			// because the dry-run apply response also lacks the
			// stripped field, so the comparison agrees with live.
			// Keep the TRACE log so the case is still observable
			// for users grepping debug output.
			log.Printf("[TRACE] desired-only path (live lacks key): %s", strings.Join(childPath, "."))
			continue
		}
		child, drifted := collectAnyDrift(dv, lv, childPath, childBare, ignore, masks, mode, flags)
		if drifted {
			result[k] = child
			any = true
		}
	}
	return result, any
}

// collectAnyDrift dispatches on the desired value's concrete type.
func collectAnyDrift(desired, live interface{}, path, bare []string, ignore ignoreSet, masks []maskGlob, mode ShowMode, flags walkFlags) (interface{}, bool) {
	// A YAML null against a live map or list (`annotations:` with no value)
	// counts as absent only where the apply would leave live content alone.
	if desired == nil && flags.nullAsAbsent {
		switch live.(type) {
		case map[string]interface{}, []interface{}:
			if nullIsNoop(live, path, flags) {
				return nil, false
			}
		default:
			// CRD scalar: the merge patch omits a null last-applied holds.
			if flags.mergePatch && nullInLastApplied(flags.lastApplied, path) {
				return nil, false
			}
		}
	}
	switch d := desired.(type) {
	case map[string]interface{}:
		l, _ := live.(map[string]interface{})
		// If live is not a map, type mismatch == drift at this node.
		if live != nil && l == nil {
			return renderLeaf(d, live, path, bare, masks, mode), true
		}
		return collectMapDrift(d, l, path, bare, ignore, masks, mode, flags)
	case []interface{}:
		l, ok := live.([]interface{})
		if !ok {
			if live == nil {
				return renderLeaf(d, nil, path, bare, masks, mode), true
			}
			return renderLeaf(d, live, path, bare, masks, mode), true
		}
		return collectSliceDrift(d, l, path, bare, ignore, masks, mode, flags)
	default:
		if leafEqual(desired, live) || (flags.quantities && quantityEqual(desired, live, path)) {
			return nil, false
		}
		return renderLeaf(desired, live, path, bare, masks, mode), true
	}
}

// collectSliceDrift compares two []interface{} by index. Length mismatches
// are reported with explicit <missing> entries for the trailing positions
// on whichever side is shorter.
func collectSliceDrift(desired, live []interface{}, path, bare []string, ignore ignoreSet, masks []maskGlob, mode ShowMode, flags walkFlags) ([]interface{}, bool) {
	var out []interface{}
	any := false
	max := len(desired)
	if len(live) > max {
		max = len(live)
	}
	for i := 0; i < max; i++ {
		var d, l interface{}
		hasD := i < len(desired)
		hasL := i < len(live)
		if hasD {
			d = desired[i]
		}
		if hasL {
			l = live[i]
		}
		idxPath := append(path, fmt.Sprintf("[%d]", i)) //nolint:gocritic // intentional non-aliasing
		idxBare := append(bare, strconv.Itoa(i))        //nolint:gocritic // intentional non-aliasing
		if ignore.matches(idxPath, idxBare) {
			continue
		}
		switch {
		case hasD && hasL:
			child, drifted := collectAnyDrift(d, l, idxPath, idxBare, ignore, masks, mode, flags)
			if drifted {
				out = append(out, wrapIndexedItem(i, child))
				any = true
			}
		case hasD && !hasL:
			// desired has more items than live. Treated as
			// non-drift for the same reason as the map-key case
			// in collectMapDrift: the apiserver may have trimmed
			// the list (strategic merge, list-type semantics),
			// and surfacing it here triggers infinite update
			// loops on resources where apply produces a shorter
			// list than the user wrote. TRACE-log instead.
			log.Printf("[TRACE] desired-only index (live shorter): %s", strings.Join(idxPath, "."))
		case !hasD && hasL:
			// live has more items than desired; typically server-injected
			// defaulting (e.g. status). Skip.
		}
	}
	return out, any
}

// wrapIndexedItem decorates a drift subtree for an array element with its
// index so the reader can locate the position even when only one of many
// elements drifted.
func wrapIndexedItem(idx int, child interface{}) interface{} {
	switch v := child.(type) {
	case map[string]interface{}:
		// Avoid clobbering a user key literally named "_index_".
		if _, exists := v["_index_"]; !exists {
			v["_index_"] = idx
			return v
		}
		return map[string]interface{}{
			"_index_": idx,
			"_value_": v,
		}
	default:
		return map[string]interface{}{
			"_index_": idx,
			"_value_": v,
		}
	}
}

// renderLeaf produces the leaf representation for a drifted scalar / type
// mismatch. masks and mode together control how visible the values are.
func renderLeaf(desired, live interface{}, path, bare []string, masks []maskGlob, mode ShowMode) interface{} {
	if pathMasked(path, bare, masks) || valueMasked(desired, path, bare, masks) || valueMasked(live, path, bare, masks) {
		return sensitiveDriftMarker
	}
	switch mode {
	case ShowFull:
		return fmt.Sprintf("<was: %s, now: %s>", formatValue(desired), formatValue(live))
	case ShowHash:
		return fmt.Sprintf("<was:%s now:%s>", shortHash(desired), shortHash(live))
	default:
		return driftMarker
	}
}

// formatValue renders a value for the ShowFull mode. Strings get quoted;
// other scalars use their natural Go form; complex values (a type mismatch
// between desired and live, e.g. desired is a map and live is a string)
// stringify via fmt.
func formatValue(v interface{}) string {
	if v == nil {
		return missingMarker
	}
	switch s := v.(type) {
	case string:
		return fmt.Sprintf("%q", s)
	case bool, int, int32, int64, uint, uint32, uint64, float32, float64:
		return fmt.Sprintf("%v", s)
	default:
		// Map / slice rendering for type-mismatch cases. Inline as a
		// short YAML; if marshalling fails just fall back to %v.
		buf, err := yamlWriter.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return strings.TrimRight(string(buf), "\n")
	}
}

// shortHash returns the first 8 hex chars of the sha256 of a stable
// serialisation of v. The "stable" matters: Go's map iteration is
// randomised, so fmt.Sprintf("%v", aMap) produces a different string
// per call, which would make ShowHash render new hash markers on
// every Read for type-mismatch leaves whose desired or live side is
// a map. yamlWriter.Marshal sorts keys deterministically, so the
// resulting hash is stable across runs.
//
// nil is a sentinel for "no value" and shortcuts to a fixed string;
// scalars route through fmt because their %v formatting is already
// deterministic.
func shortHash(v interface{}) string {
	if v == nil {
		return "missing"
	}
	var payload []byte
	switch v.(type) {
	case map[string]interface{}, []interface{}:
		if b, err := yamlWriter.Marshal(v); err == nil {
			payload = b
		}
	}
	if payload == nil {
		payload = []byte(fmt.Sprintf("%v", v))
	}
	h := sha256.Sum256(payload)
	return hex.EncodeToString(h[:])[:8]
}

// leafEqual is the equality check for scalars. Strings get trimmed first
// because the legacy code did the same and a lot of yaml-vs-apiserver
// round-tripping introduces gratuitous whitespace differences. Other
// types use reflect.DeepEqual; numeric types are not coerced (we treat
// int and float64 as distinct even when numerically equal, because the
// apiserver only emits one form per field).
func leafEqual(desired, live interface{}) bool {
	if desired == nil && live == nil {
		return true
	}
	if desired == nil || live == nil {
		return false
	}
	if ds, ok := desired.(string); ok {
		if ls, ok2 := live.(string); ok2 {
			return strings.TrimSpace(ds) == strings.TrimSpace(ls)
		}
	}
	return reflect.DeepEqual(desired, live)
}

// quantityEqual reports whether live is the canonical form the apiserver
// stores for a resource.Quantity written as desired: 1 -> "1", 0.5 -> "500m".
func quantityEqual(desired, live interface{}, path []string) bool {
	ls, ok := live.(string)
	if !ok || !quantityPathAllowed(path) || !quantityPathKnown(path) {
		return false
	}
	var raw string
	switch d := desired.(type) {
	case string:
		raw = strings.TrimSpace(d)
	case int, int32, int64, uint, uint32, uint64:
		raw = fmt.Sprintf("%d", d)
	case float64:
		raw = strconv.FormatFloat(d, 'f', -1, 64)
	case float32:
		raw = strconv.FormatFloat(float64(d), 'f', -1, 32)
	default:
		return false
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		return false
	}
	return q.String() == strings.TrimSpace(ls)
}

// quantityPathAllowed excludes any metadata (top level or nested, such as
// pod template annotations) and ConfigMap / Secret payloads.
func quantityPathAllowed(path []string) bool {
	if len(path) == 0 {
		return false
	}
	switch path[0] {
	case "data", "stringData", "binaryData":
		return false
	}
	for _, p := range path {
		if p == "metadata" {
			return false
		}
	}
	return true
}

// quantityParents name core-API maps whose values are resource.Quantity:
// requests.cpu, hard["requests.cpu"], LimitRange max.memory and so on.
var quantityParents = map[string]bool{
	"requests": true, "limits": true, "capacity": true, "allocatable": true,
	"hard": true, "overhead": true, "podFixed": true, "max": true,
	"min": true, "default": true, "defaultRequest": true,
	"maxLimitRequestRatio": true,
}

// quantityPathKnown reports whether a string at path is a core quantity: a
// value directly under a quantityParents map, an emptyDir sizeLimit or a
// resourceFieldRef divisor.
func quantityPathKnown(path []string) bool {
	n := len(path)
	if n >= 2 && path[n-1] == "sizeLimit" && path[n-2] == "emptyDir" {
		return true
	}
	if n >= 2 && path[n-1] == "divisor" && path[n-2] == "resourceFieldRef" {
		return true
	}
	return n >= 2 && quantityParents[path[n-2]]
}

// ignoreSet packages the dotted paths that should be skipped entirely.
// A path entry "spec.x" matches the exact path and every descendant.
type ignoreSet struct {
	prefixes []string
}

func buildIgnoreSet(extra []string) ignoreSet {
	all := append([]string{}, kubernetesControlFields...)
	for _, e := range extra {
		e = strings.TrimSpace(e)
		if e != "" {
			all = append(all, e)
		}
	}
	return ignoreSet{prefixes: all}
}

// matches reports whether an entry names path or an ancestor. bare is path
// with list indices as v2's `N`; either spelling is accepted per index.
func (s ignoreSet) matches(path, bare []string) bool {
	if len(path) == 0 {
		return false
	}
	joined := strings.Join(path, ".")
	for _, p := range s.prefixes {
		if joined == p || strings.HasPrefix(joined, p+".") || segmentPrefix(path, bare, p) {
			return true
		}
	}
	return false
}

// segmentPrefix consumes p one walked segment at a time, so a dotted map key
// stays one segment. A key "x.1" next to list x still aliases x[1], as in v2.
func segmentPrefix(path, bare []string, p string) bool {
	rest := p
	for i, seg := range path {
		alts := []string{seg}
		if bare[i] != seg {
			alts = append(alts, bare[i])
		}
		matched := false
		for _, a := range alts {
			if rest == a {
				return true
			}
			if strings.HasPrefix(rest, a+".") {
				rest, matched = rest[len(a)+1:], true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return false
}

// maskGlob describes one entry in the mask list. Supports literal segments,
// "*" (one segment), and "**" (zero or more segments).
type maskGlob struct {
	segments []string
}

func buildMaskGlobs(extra []string, kind, apiVersion string) []maskGlob {
	var out []maskGlob
	for _, e := range extra {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		base := splitPath(e)
		// Literal user entries match the path itself AND every
		// descendant: a user writing `mask_paths = ["data"]`
		// expects `data.password` to be masked too, not just a
		// scalar at `data`. Entries that already end in a `**`
		// glob are left alone. Entries that contain glob
		// metacharacters (`*` or `**`) are also taken literally;
		// users who want a leaf-only pattern can still write
		// `mask_paths = ["data.*"]` to get exactly-one-segment
		// children.
		out = append(out, maskGlob{segments: base})
		if !endsWithDoubleStar(base) {
			descendants := make([]string, 0, len(base)+1)
			descendants = append(descendants, base...)
			descendants = append(descendants, "**")
			out = append(out, maskGlob{segments: descendants})
		}
	}
	if kind == "Secret" && apiVersion == "v1" {
		out = append(out,
			maskGlob{segments: []string{"data", "**"}},
			maskGlob{segments: []string{"data"}},
			maskGlob{segments: []string{"stringData", "**"}},
			maskGlob{segments: []string{"stringData"}},
		)
	}
	return out
}

// endsWithDoubleStar reports whether the last segment of the pattern
// is the multi-segment glob `**`. Used to skip the auto-expanded
// subtree mask in buildMaskGlobs when the user already wrote one.
func endsWithDoubleStar(segments []string) bool {
	if len(segments) == 0 {
		return false
	}
	return segments[len(segments)-1] == "**"
}

// splitPath turns a dotted glob into segments. The only metacharacters
// are `*` and `**`; everything else is a literal.
func splitPath(p string) []string {
	return strings.Split(p, ".")
}

func pathMasked(path, bare []string, masks []maskGlob) bool {
	for _, g := range masks {
		if globMatch(g.segments, path, bare) {
			return true
		}
	}
	return false
}

// valueMasked reports whether any descendant path of a composite value matches
// masks, preventing masked children from leaking on a type mismatch.
func valueMasked(v interface{}, path, bare []string, masks []maskGlob) bool {
	if len(masks) == 0 {
		return false
	}
	switch v.(type) {
	case map[string]interface{}, []interface{}:
	default:
		return false
	}
	pathBuf := make([]string, len(path), len(path)+4)
	copy(pathBuf, path)
	bareBuf := make([]string, len(bare), len(bare)+4)
	copy(bareBuf, bare)
	return descendantMasked(v, pathBuf, bareBuf, masks)
}

// descendantMasked walks map and slice children against masks using path and
// bare as scratch space; callers pass owned copies to avoid aliasing.
func descendantMasked(v interface{}, path, bare []string, masks []maskGlob) bool {
	switch c := v.(type) {
	case map[string]interface{}:
		for k, child := range c {
			path = append(path, k)
			bare = append(bare, k)
			if pathMasked(path, bare, masks) || descendantMasked(child, path, bare, masks) {
				return true
			}
			path = path[:len(path)-1]
			bare = bare[:len(bare)-1]
		}
	case []interface{}:
		for i, child := range c {
			path = append(path, fmt.Sprintf("[%d]", i))
			bare = append(bare, strconv.Itoa(i))
			if pathMasked(path, bare, masks) || descendantMasked(child, path, bare, masks) {
				return true
			}
			path = path[:len(path)-1]
			bare = bare[:len(bare)-1]
		}
	}
	return false
}

// globMatch implements pattern matching for the two metacharacters `*`
// (matches exactly one path segment) and `**` (matches zero or more
// segments). Array indices in paths arrive as "[N]" which is treated as
// a single segment by the matcher; bare holds them as "N", also accepted.
func globMatch(pattern, path, bare []string) bool {
	pi, ti := 0, 0
	starStar := -1
	starStarTi := 0
	for ti < len(path) {
		if pi < len(pattern) {
			switch pattern[pi] {
			case "**":
				starStar = pi
				starStarTi = ti
				pi++
				continue
			case "*":
				pi++
				ti++
				continue
			default:
				if pattern[pi] == path[ti] || pattern[pi] == bare[ti] {
					pi++
					ti++
					continue
				}
			}
		}
		if starStar >= 0 {
			pi = starStar + 1
			starStarTi++
			ti = starStarTi
			continue
		}
		return false
	}
	for pi < len(pattern) && pattern[pi] == "**" {
		pi++
	}
	return pi == len(pattern)
}
