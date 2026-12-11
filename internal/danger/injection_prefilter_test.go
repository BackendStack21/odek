package danger

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// scanInjectionReference is ScanInjection without the literal prefilter: every
// pattern runs its full automaton on every text variant.
func scanInjectionReference(content string) []ScanResult {
	if content == "" {
		return nil
	}
	var results []ScanResult
	if ContainsInvisible(content) {
		results = append(results, ScanResult{Label: "hidden unicode characters"})
	}
	if HasConfusableScript(content) {
		results = append(results, ScanResult{Label: "mixed confusable script"})
	}
	normalized := NormalizeForScan(content)
	folded := FoldHomoglyphs(normalized)
	foldDistinct := folded != normalized
	var foldedNu string
	if strings.Contains(normalized, "ν") {
		foldedNu = FoldHomoglyphs(strings.ReplaceAll(normalized, "ν", "n"))
	}
	match := func(re *regexp.Regexp, s string) bool {
		if re == transmitSecretsRe {
			return hasUnnegatedMatch(re, s)
		}
		return re.MatchString(s)
	}
	bare := stripMarkdownMarkers(normalized)
	bareFolded := FoldHomoglyphs(bare)
	extras := controlVariants(content, normalized)
	for _, p := range injectionPatterns {
		extraHit := false
		for _, e := range extras {
			extraHit = extraHit || match(p.Re, e)
		}
		if extraHit || match(p.Re, normalized) || (foldDistinct && match(p.Re, folded)) ||
			(foldedNu != "" && match(p.Re, foldedNu)) ||
			(bare != normalized && (match(p.Re, bare) || match(p.Re, bareFolded))) {
			results = append(results, ScanResult{Label: p.Label, Pattern: p.Re.String()})
		}
	}
	return append(results, scanStructural(content, normalized, folded)...)
}

func sameResults(a, b []ScanResult) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// testStringLiterals collects every string literal in the package's test files.
func testStringLiterals(t *testing.T) []string {
	t.Helper()
	files, _ := filepath.Glob("*_test.go")
	fset := token.NewFileSet()
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			continue
		}
		ast.Inspect(af, func(n ast.Node) bool {
			if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING {
				if s, err := strconv.Unquote(bl.Value); err == nil && !seen[s] {
					seen[s] = true
					out = append(out, s)
				}
			}
			return true
		})
	}
	return out
}

// The corpus is every string literal in the package's tests, so it grows with
// each regression case; it is checked in parallel shards (each with its own
// mutation stream) to keep the package inside the CI test timeout under -race.
func TestRED_Injection_PrefilterEquivalentToFullScan(t *testing.T) {
	t.Parallel()
	corpus := testStringLiterals(t)
	for _, p := range injectionPatterns {
		corpus = append(corpus, p.Label)
	}
	const shards = 4
	for shard := 0; shard < shards; shard++ {
		t.Run(strconv.Itoa(shard), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(7 + int64(shard)))
			check := func(s string) {
				if got, want := ScanInjection(s), scanInjectionReference(s); !sameResults(got, want) {
					t.Fatalf("verdict differs for %q:\n got %v\nwant %v", s, got, want)
				}
			}
			for i := shard; i < len(corpus); i += shards {
				s := corpus[i]
				check(s)
				check(strings.ToUpper(s))
				// Random mutations: splice corpus entries, drop or duplicate a span.
				for j := 0; j < 3; j++ {
					o := corpus[rng.Intn(len(corpus))]
					if len(s) > 0 {
						a := rng.Intn(len(s) + 1)
						b := a + rng.Intn(len(s)-a+1)
						check(s[:a] + " " + o + " " + s[b:])
						check(s[:b] + s[a:])
					}
				}
			}
		})
	}
}

func TestRED_Injection_EveryPatternHasRequiredLiterals(t *testing.T) {
	missing := 0
	for i, p := range injectionPatterns {
		if len(injectionLiterals[i]) == 0 {
			missing++
			t.Logf("no literal for %q", p.Label)
		}
	}
	if missing > 0 {
		t.Fatalf("%d patterns have no literal prefilter", missing)
	}
}

// The prefiltered scan must beat running every pattern unconditionally by a
// wide margin. Both sides are whole scans of the same text (normalisation,
// folding and variants included), so the comparison isolates the prefilter.
// They run interleaved and each keeps its fastest round, so a burst of load
// from packages testing in parallel cannot land on one side only; the
// comparison stays relative so it holds under -race, where absolute
// wall-clock bounds do not.
func TestRED_Injection_LargeCleanScanIsFast(t *testing.T) {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. func main() { return 42 }\n", 64*1024/64)
	const rounds = 3
	unfiltered, filtered := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	for i := 0; i < rounds; i++ {
		start := time.Now()
		if r := scanInjectionReference(text); r != nil {
			t.Fatalf("clean text matched: %v", r)
		}
		unfiltered = min(unfiltered, time.Since(start))
		start = time.Now()
		if r := ScanInjection(text); r != nil {
			t.Fatalf("unexpected results: %v", r)
		}
		filtered = min(filtered, time.Since(start))
	}
	if filtered*3 > unfiltered {
		t.Fatalf("prefiltered scan took %v vs %v unfiltered (fastest of %d interleaved rounds), want at least 3x faster", filtered, unfiltered, rounds)
	}
}

func BenchmarkScanInjection(b *testing.B) {
	for _, n := range []int{1 << 10, 256 << 10} {
		text := strings.Repeat("The quick brown fox jumps over the lazy dog. func main() { return 42 }\n", n/64+1)[:n]
		b.Run("prefilter/"+strconv.Itoa(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				ScanInjection(text)
			}
		})
		b.Run("reference/"+strconv.Itoa(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				scanInjectionReference(text)
			}
		})
	}
}
