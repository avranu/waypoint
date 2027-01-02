package project

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

func TestValidEmoji(t *testing.T) {
	for _, s := range []string{"🚀", "🏠", "⚙️", "👩‍💻", "🇸🇪", "👍🏽", "⭐", "🧪"} {
		if !ValidEmoji(s) {
			t.Errorf("%q should be an emoji", s)
		}
	}
	for _, s := range []string{"", "a", "rocket", "1", "#", "🚀 x", "<b>", "\u200d", "\ufe0f", "🚀\n", strings.Repeat("🚀", 15), "é", "→"} {
		if ValidEmoji(s) {
			t.Errorf("%q should not be an emoji", s)
		}
	}
}

// The palette Waypoint picks from is the one project settings offers.
func TestLookPaletteMatchesWeb(t *testing.T) {
	b, err := os.ReadFile("../../../web/src/lib/theme.ts")
	if err != nil {
		t.Skip("web sources not here:", err)
	}
	src := string(b)
	colors := src[strings.Index(src, "export const PROJECT_COLORS"):]
	var web []string
	for _, m := range regexp.MustCompile(`'(#[0-9a-f]{6})'`).FindAllStringSubmatch(colors, -1) {
		web = append(web, m[1])
	}
	if !slices.Equal(web, LookColors) {
		t.Errorf("LookColors %v differ from PROJECT_COLORS %v", LookColors, web)
	}
	start := strings.Index(src, "export const BACKGROUNDS")
	if start < 0 {
		t.Fatal("BACKGROUNDS not found in theme.ts")
	}
	rest := src[start:]
	eq := strings.Index(rest, "= [")
	if eq < 0 {
		t.Fatal("BACKGROUNDS array literal not found in theme.ts")
	}
	arr := rest[eq:]
	end := strings.Index(arr, "]")
	if end < 0 {
		t.Fatal("BACKGROUNDS closing bracket not found in theme.ts")
	}
	bgs := arr[:end]
	var webBg []string
	for _, m := range regexp.MustCompile(`id: '([a-z]+)'`).FindAllStringSubmatch(bgs, -1) {
		webBg = append(webBg, m[1])
	}
	if !slices.Equal(webBg, LookBackgrounds) {
		t.Errorf("LookBackgrounds %v differ from BACKGROUNDS %v", LookBackgrounds, webBg)
	}
}

func TestDefaultLook(t *testing.T) {
	a, b := DefaultLook("WP"), DefaultLook("wp")
	if a != b || a.Icon != "" || a.Background != "" || !slices.Contains(LookColors, a.Color) {
		t.Errorf("default look = %+v / %+v", a, b)
	}
}

func lookOf(t *testing.T, r *rig, key string) *Project {
	t.Helper()
	p, err := r.svc.GetProject(r.Ctx, r.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPickLookKeywords(t *testing.T) {
	for _, c := range []struct {
		name, key, desc, icon string
	}{
		{"Marketing website", "MKT", "", "🌐"},
		{"Payments API", "PAY", "", "🛰️"},
		{"Garden", "GRD", "", "🌱"},
		{"Docs", "DOC", "", "📚"},
		{"Atlas", "AT", "city maps", "🗺️"},
		{"Zebra", "ZZ", "a game about llamas", "🎮"},
		{"Infrastructure", "INF", "", "🏗️"},
	} {
		got := PickLook(&Project{Name: c.name, Key: c.key, Description: c.desc}, nil, LookChoice{})
		if got.Icon != c.icon {
			t.Errorf("%q: icon %s, want %s", c.name, got.Icon, c.icon)
		}
		if err := (&got).Validate(); err != nil {
			t.Errorf("%q: %v", c.name, err)
		}
	}
	a := PickLook(&Project{Name: "Qwxz", Key: "QW"}, nil, LookChoice{})
	if a.Icon == "" || a != PickLook(&Project{Name: "Qwxz", Key: "QW"}, nil, LookChoice{}) {
		t.Errorf("fallback not stable: %+v", a)
	}
	b := PickLook(&Project{Name: "Garden", Key: "GRD"}, []LookChoice{{Icon: "🌱"}}, LookChoice{})
	if b.Icon == "🌱" || b.Icon == "" {
		t.Errorf("a taken icon was chosen: %+v", b)
	}
	for _, ic := range fallbackIcons {
		if !ValidEmoji(ic) {
			t.Errorf("fallback %q is not an emoji", ic)
		}
	}
	for _, r := range iconRules() {
		if !ValidEmoji(r.icon) {
			t.Errorf("rule icon %q is not an emoji", r.icon)
		}
	}
}

func TestProjectLookPickedOnCreate(t *testing.T) {
	r := newRig(t, Hooks{})
	colors, bgs, icons := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, name := range []string{"Alpha", "Beta", "Gamma", "Delta", "Epsilon", "Zeta", "Eta"} {
		p := r.createProject(t, r.admin, name, "")
		if p.Look != LookGenerated || p.Icon == "" || p.Background == "" || !slices.Contains(LookColors, p.Color) {
			t.Fatalf("%s: look=%q icon=%q color=%q bg=%q", name, p.Look, p.Icon, p.Color, p.Background)
		}
		colors[p.Color], bgs[p.Background], icons[p.Icon] = true, true, true
	}
	if len(colors) != 7 || len(bgs) != 7 || len(icons) != 7 {
		t.Errorf("not all different: %d colours, %d backgrounds, %d icons", len(colors), len(bgs), len(icons))
	}
	n, c := "Mine", "#ef4444"
	mine, err := r.svc.CreateProject(r.Ctx, r.admin, Input{Name: &n, Color: &c})
	if err != nil || mine.Look != LookCustom || mine.Icon != "" || mine.Background != "" || mine.Color != c {
		t.Fatalf("explicit colour: %v %+v", err, mine)
	}
}

func TestSweepLooksStylesAutoOnly(t *testing.T) {
	r := newRig(t, Hooks{})
	old := r.createProject(t, r.admin, "Old", "")
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `UPDATE projects SET look='auto', icon='', background='' WHERE id=?`, old.ID); err != nil {
		t.Fatal(err)
	}
	icon := "🎸"
	mine := r.createProject(t, r.admin, "Band", "")
	if _, err := r.svc.UpdateProject(r.Ctx, r.admin, mine.Key, Input{Icon: &icon}); err != nil {
		t.Fatal(err)
	}
	plain := r.createProject(t, r.admin, "Plain", "")
	if _, err := r.svc.ResetLook(r.Ctx, r.admin, plain.Key); err != nil {
		t.Fatal(err)
	}
	r.st.SweepLooks(r.Ctx)
	if p := lookOf(t, r, old.Key); p.Look != LookGenerated || p.Icon == "" || p.Background == "" {
		t.Errorf("auto project not styled: %+v", p)
	}
	if p := lookOf(t, r, mine.Key); p.Look != LookCustom || p.Icon != "🎸" {
		t.Errorf("custom look changed: %+v", p)
	}
	if p := lookOf(t, r, plain.Key); p.Look != LookPlain || p.Icon != "" || p.Background != "" {
		t.Errorf("plain look changed: %+v", p)
	}
	before := lookOf(t, r, old.Key)
	r.st.SweepLooks(r.Ctx)
	if got := lookOf(t, r, old.Key); got.Icon != before.Icon || got.Color != before.Color {
		t.Errorf("sweep restyled a styled project")
	}
}

func TestProjectLookCustomRegenerateReset(t *testing.T) {
	r := newRig(t, Hooks{})
	p := r.createProject(t, r.admin, "Garden", "")
	cur := lookOf(t, r, p.Key)
	if cur.Look != LookGenerated {
		t.Fatal("not generated")
	}
	if got, err := r.svc.UpdateProject(r.Ctx, r.admin, p.Key, Input{Icon: &cur.Icon, Color: &cur.Color, Background: &cur.Background}); err != nil || got.Look != LookGenerated {
		t.Fatalf("resaving the same look: %v %q", err, got.Look)
	}
	icon := "🌻"
	got, err := r.svc.UpdateProject(r.Ctx, r.admin, p.Key, Input{Icon: &icon})
	if err != nil || got.Look != LookCustom || got.Icon != "🌻" {
		t.Fatalf("person's change: %v %+v", err, got)
	}
	r.st.SweepLooks(r.Ctx)
	if got := lookOf(t, r, p.Key); got.Icon != "🌻" || got.Look != LookCustom {
		t.Fatalf("a person's look was replaced: %+v", got)
	}

	sam := r.User("sam", false)
	if _, err := r.svc.RegenerateLook(r.Ctx, sam, p.Key); err == nil {
		t.Error("a non-member regenerated a look")
	}
	if _, err := r.svc.ResetLook(r.Ctx, sam, p.Key); err == nil {
		t.Error("a non-member reset a look")
	}
	prev := lookOf(t, r, p.Key)
	for i := 0; i < 4; i++ {
		next, err := r.svc.RegenerateLook(r.Ctx, r.admin, p.Key)
		if err != nil || next.Look != LookGenerated {
			t.Fatalf("pick another: %v %+v", err, next)
		}
		if next.Icon == prev.Icon || next.Color == prev.Color || next.Background == prev.Background {
			t.Errorf("pick another kept a part: %s %s %s -> %s %s %s", prev.Icon, prev.Color, prev.Background, next.Icon, next.Color, next.Background)
		}
		prev = next
	}

	got, err = r.svc.ResetLook(r.Ctx, r.admin, p.Key)
	if err != nil || got.Look != LookPlain || got.Icon != "" || got.Background != "" || got.Color != DefaultLook(p.Key).Color {
		t.Fatalf("reset: %v %+v", err, got)
	}
	r.st.SweepLooks(r.Ctx)
	if lookOf(t, r, p.Key).Look != LookPlain {
		t.Error("a reset look was styled again without Pick another")
	}
	got, err = r.svc.RegenerateLook(r.Ctx, r.admin, p.Key)
	if err != nil || got.Look != LookGenerated {
		t.Fatalf("pick another after reset: %v %+v", err, got)
	}
}

// A person's edit made while the sweep was working beats the automatic pick.
func TestProjectLookEditDuringSweep(t *testing.T) {
	r := newRig(t, Hooks{})
	p := r.createProject(t, r.admin, "Race", "")
	icon := "🎸"
	if _, err := r.svc.UpdateProject(r.Ctx, r.admin, p.Key, Input{Icon: &icon}); err != nil {
		t.Fatal(err)
	}
	changed, err := r.st.saveLook(r.Ctx, kernel.SystemActor(), p, LookChoice{Icon: "🚀", Color: "#14b8a6", Background: "ocean"}, LookGenerated, "picked", true)
	if err != nil || changed {
		t.Fatalf("saveLook onlyAuto over a custom look: changed=%v err=%v", changed, err)
	}
	if got := lookOf(t, r, p.Key); got.Icon != "🎸" || got.Look != LookCustom {
		t.Errorf("look = %+v", got)
	}
}
