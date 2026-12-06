package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ravistakumar/holdfast/internal/jsonx"
)

// DefaultCollection is the state collection used when none is named.
const DefaultCollection = "default"

// MaxNesting is how deeply arrays and objects may be nested in any stored
// JSON value. Real data is nowhere near it; the limit exists so that every
// accepted value can be decoded again by any JSON parser, including the one
// that replays the log.
const MaxNesting = 100

var (
	// Namespace names become directory names, so they are restricted to
	// characters that are safe on every filesystem. Lowercase only: macOS and
	// Windows filesystems fold case, and two names that differ only by case
	// must not collide on disk.
	namespaceRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	collectionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	idRE         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	entityTypeRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// ValidateNamespace reports whether name is a legal namespace name.
func ValidateNamespace(name string) error {
	// A trailing dot is silently dropped by some filesystems, which would
	// make "a" and "a." the same directory.
	if !namespaceRE.MatchString(name) || strings.HasSuffix(name, ".") {
		return Errorf(CodeInvalidArgument,
			"namespace %q is not valid: use 1-128 characters from a-z, 0-9, '.', '_' and '-', starting with a letter or digit and not ending with '.'", name)
	}
	if runtime.GOOS == "windows" && windowsReserved(name) {
		return Errorf(CodeInvalidArgument,
			"namespace %q is not usable on Windows, where that name is reserved for a device; choose another name", name)
	}
	return nil
}

// windowsReserved reports whether Windows treats name as a device rather than
// a file, whatever extension follows it.
func windowsReserved(name string) bool {
	base, _, _ := strings.Cut(name, ".")
	switch base {
	case "con", "prn", "aux", "nul":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt")) {
		return base[3] >= '0' && base[3] <= '9'
	}
	return false
}

// syncDir flushes a directory, so that entries created, renamed or removed in
// it survive a crash. Directories cannot be flushed on Windows.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func checkCollection(name string) (string, error) {
	if name == "" {
		return DefaultCollection, nil
	}
	if !collectionRE.MatchString(name) {
		return "", Errorf(CodeInvalidArgument,
			"collection %q is not valid: use 1-128 letters, digits, '.', '_' and '-', starting with a letter or digit", name)
	}
	return name, nil
}

func checkID(field, id string) error {
	if !idRE.MatchString(id) {
		return Errorf(CodeInvalidArgument,
			"%s %q is not valid: use 1-128 letters, digits, '.', '_', ':' and '-', starting with a letter or digit", field, id)
	}
	return nil
}

// checkText validates a short free-form string: valid UTF-8, no control
// characters, within maxBytes. Empty is allowed unless required is set.
func checkText(field, s string, maxBytes int, required bool) error {
	if s == "" {
		if required {
			return Errorf(CodeInvalidArgument, "%s is required", field)
		}
		return nil
	}
	if len(s) > maxBytes {
		return Errorf(CodeInvalidArgument, "%s is %d bytes; the limit is %d", field, len(s), maxBytes)
	}
	if !utf8.ValidString(s) {
		return Errorf(CodeInvalidArgument, "%s is not valid UTF-8", field)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return Errorf(CodeInvalidArgument, "%s must not contain control characters", field)
		}
	}
	return nil
}

// checkObject bounds the encoded size and nesting of a user-supplied JSON
// object.
func checkObject(field string, obj map[string]any, maxBytes int) error {
	if len(obj) == 0 {
		return nil
	}
	b, err := jsonx.Marshal(obj)
	if err != nil {
		return Errorf(CodeInvalidArgument, "%s cannot be encoded as JSON: %v", field, err)
	}
	if len(b) > maxBytes {
		return Errorf(CodePayloadTooLarge, "%s is %d bytes; the limit is %d", field, len(b), maxBytes)
	}
	return checkNesting(field, b)
}

// checkNesting rejects JSON nested deeper than MaxNesting.
func checkNesting(field string, raw []byte) error {
	if depth := jsonDepth(raw); depth > MaxNesting {
		return Errorf(CodeInvalidArgument, "%s is nested %d levels deep; the limit is %d", field, depth, MaxNesting)
	}
	return nil
}

// jsonDepth returns how deeply arrays and objects are nested in a JSON text.
// Brackets inside strings do not count. On text that is not valid JSON the
// result is meaningless but harmless: the caller rejects it anyway.
func jsonDepth(raw []byte) int {
	depth, deepest := 0, 0
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			switch c {
			case '\\':
				i++ // the escaped character is not a quote
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
			deepest = max(deepest, depth)
		case '}', ']':
			depth--
		}
	}
	return deepest
}

// checkJSON validates and compacts a raw JSON value.
func checkJSON(field string, raw json.RawMessage, maxBytes int, required bool) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		if required {
			return nil, Errorf(CodeInvalidArgument, "%s is required", field)
		}
		return nil, nil
	}
	if len(raw) > maxBytes {
		return nil, Errorf(CodePayloadTooLarge, "%s is %d bytes; the limit is %d", field, len(raw), maxBytes)
	}
	if err := checkNesting(field, raw); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, Errorf(CodeInvalidArgument, "%s is not valid JSON: %v", field, err)
	}
	return buf.Bytes(), nil
}

// clampLimit applies a default and an upper bound to a page size.
func clampLimit(n, def, max int) int {
	switch {
	case n <= 0:
		return def
	case n > max:
		return max
	}
	return n
}

// encodeCursor packs the position of the last returned item into an opaque
// string.
func encodeCursor(parts ...string) string {
	b, _ := json.Marshal(parts)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string, n int) ([]string, error) {
	var parts []string
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &parts)
	}
	if err != nil || len(parts) != n {
		return nil, Errorf(CodeInvalidArgument, "cursor is not valid; pass next_cursor from the previous response unchanged")
	}
	return parts, nil
}

// mergePatch applies an RFC 7386 JSON merge patch to target and returns the
// result as a new map: keys in patch replace keys in target, a null value
// deletes the key, and nested objects are merged recursively. Neither input
// is modified, which matters because target may be visible to readers.
func mergePatch(target, patch map[string]any) map[string]any {
	out := make(map[string]any, len(target)+len(patch))
	for k, v := range target {
		out[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			existing, _ := out[k].(map[string]any)
			out[k] = mergePatch(existing, sub)
			continue
		}
		out[k] = v
	}
	return out
}

// mergeJSON applies patch to current as a JSON merge patch. A patch that is
// not an object replaces current. A patch that is an object is merged into
// current, or into an empty object if current is not one, so that the nulls
// in a patch always delete and are never stored. Numbers are carried through
// as written, so large integers are not rounded.
func mergeJSON(current, patch json.RawMessage) (json.RawMessage, error) {
	pat, ok := decodeObject(patch)
	if !ok {
		return patch, nil
	}
	cur, _ := decodeObject(current) // nil if current is not an object
	return jsonx.Marshal(mergePatch(cur, pat))
}

// decodeObject decodes raw as a JSON object, preserving number precision. It
// reports false if raw is not an object.
func decodeObject(raw json.RawMessage) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, false
	}
	return obj, true
}

// encodeVector packs a vector as base64 over little-endian float32s. This is
// how vectors are stored in the log: about 2.7x smaller than a JSON array.
func encodeVector(v []float32) string {
	if len(v) == 0 {
		return ""
	}
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func decodeVector(s string) ([]float32, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b)%4 != 0 {
		return nil, fmt.Errorf("vector is not validly encoded")
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v, nil
}

// normalizeName folds a name to the form used for matching: lowercase, with
// every run of punctuation or whitespace collapsed to one space. "ACME, Inc."
// and "acme inc" normalize to the same string.
//
// Combining marks are part of the word they sit on. In many scripts they are
// the vowels, so dropping them would make different names equal. Text is
// compared as given: a precomposed letter and the same letter spelled with a
// combining mark are different strings here, because telling them apart needs
// Unicode tables that are not in the standard library.
func normalizeName(s string) string {
	var b strings.Builder
	pendingSpace := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(unicode.ToLower(r))
		} else {
			pendingSpace = true
		}
	}
	if b.Len() == 0 {
		// A name made only of symbols: fall back to the raw text so it can
		// still be matched exactly.
		return strings.ToLower(strings.TrimSpace(s))
	}
	return b.String()
}

type actorKey struct{}

// WithActor returns a context that attributes writes to actor. The actor is
// stored in every log record the write produces, which is what makes the log
// an audit trail.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// ActorFrom returns the actor set by WithActor, or the empty string.
func ActorFrom(ctx context.Context) string {
	actor, _ := ctx.Value(actorKey{}).(string)
	return actor
}
