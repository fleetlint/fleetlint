package stacks_test

import (
	"reflect"
	"testing"
	"testing/fstest"

	data "github.com/fleetlint/catalog"

	"github.com/fleetlint/fleetlint/internal/stacks"
	"github.com/fleetlint/fleetlint/internal/testutil"
)

func TestDetectWithTheCatalogStacks(t *testing.T) {
	t.Parallel()
	defs, err := stacks.Load(data.Stacks)
	if err != nil || len(defs) == 0 {
		t.Fatalf("catalog stacks: %v (%d)", err, len(defs))
	}
	cases := map[string]struct {
		files map[string]string
		want  []string
	}{
		"go":                    {map[string]string{"go.mod": "module x\n"}, []string{"go"}},
		"kotlin gradle":         {map[string]string{"build.gradle.kts": "plugins { kotlin(\"jvm\") }\n"}, []string{"kotlin"}},
		"java groovy gradle":    {map[string]string{"build.gradle": "plugins { id 'java' }\n"}, []string{"java"}},
		"android thin shell":    {map[string]string{"settings.gradle.kts": "include(\":androidApp\")\n", "androidApp/build.gradle.kts": "plugins { alias(libs.plugins.androidApplication) }\n"}, []string{"kotlin"}},
		"java modules":          {map[string]string{"settings.gradle": "include 'app'\n", "app/build.gradle": "plugins { id 'application' }\n"}, []string{"java"}},
		"kotlin module":         {map[string]string{"settings.gradle.kts": "include(\":app\")\n", "app/build.gradle.kts": "plugins { id(\"org.jetbrains.kotlin.jvm\") }\n"}, []string{"kotlin"}},
		"flutter android shell": {map[string]string{"pubspec.yaml": "name: a\n", "android/app/build.gradle.kts": "plugins { id(\"kotlin-android\") }\n"}, []string{"flutter"}},
		"hugo legacy":           {map[string]string{"config.toml": "baseURL = 'https://x'\n", "content/_index.md": "x"}, []string{"hugo"}},
		"hugo modules":          {map[string]string{"hugo.toml": "x", "go.mod": "module site\n"}, []string{"hugo"}},
		"hugo with go code":     {map[string]string{"hugo.toml": "x", "go.mod": "module site\n", "main.go": "package main\n"}, []string{"go", "hugo"}},
		"toml without content":  {map[string]string{"config.toml": "baseURL = 'https://x'\n"}, []string{}},
		"dotnet project":        {map[string]string{"src/App/App.csproj": "<Project/>"}, []string{"dotnet"}},
		"terraform root":        {map[string]string{"main.tf": "x", "modules/vpc/main.tf": "x"}, []string{"terraform"}},
		"terraform below":       {map[string]string{"go.mod": "module x\n", "infra/main.tf": "x"}, []string{"go"}},
		"opentofu":              {map[string]string{"main.tofu": "x"}, []string{"terraform"}},
		"helm chart":            {map[string]string{"Chart.yaml": "name: a\n"}, []string{"helm"}},
		"ansible config":        {map[string]string{"ansible.cfg": "[defaults]\n"}, []string{"ansible"}},
		"ansible playbook":      {map[string]string{"site.yml": "---\n- name: all\n  hosts: all\n"}, []string{"ansible"}},
		"a site.yml of others":  {map[string]string{"site.yml": "title: my site\n"}, []string{}},
		"swift package":         {map[string]string{"Package.swift": "x"}, []string{"swift"}},
		"xcode project":         {map[string]string{"App.xcodeproj/project.pbxproj": "x"}, []string{"swift"}},
		"flutter ios shell":     {map[string]string{"pubspec.yaml": "name: a\n", "ios/Runner.xcodeproj/project.pbxproj": "x"}, []string{"flutter"}},
		"elixir":                {map[string]string{"mix.exs": "x"}, []string{"elixir"}},
		"dotnet fixture only":   {map[string]string{"testdata/x/App.csproj": "<Project/>"}, []string{}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := stacks.Detect(testutil.Fixture(t, tc.files), defs)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLegacyDetectionIsUnchanged(t *testing.T) {
	t.Parallel()
	defs := stacks.Legacy()
	r := testutil.Fixture(t, map[string]string{"pubspec.yaml": "name: a\n", "build.gradle": "x"})
	if got := stacks.Detect(r, defs); !reflect.DeepEqual(got, []string{"flutter"}) {
		t.Fatalf("a root Groovy build file next to a pubspec stays Flutter: %v", got)
	}
	r = testutil.Fixture(t, map[string]string{"pubspec.yaml": "name: a\n", "build.gradle.kts": "x"})
	if got := stacks.Detect(r, defs); !reflect.DeepEqual(got, []string{"flutter", "kotlin"}) {
		t.Fatalf("a root build.gradle.kts is a real Gradle project: %v", got)
	}
}

// A catalog that uses the keys of engine level 8 is taken at its word: a
// marker without unless_root has none.
func TestUnlessRootIsOnlyAddedToOlderCatalogs(t *testing.T) {
	t.Parallel()
	load := func(extra string) stacks.Marker {
		defs, err := stacks.Load(fstest.MapFS{
			"stacks/cpp.yaml": {Data: []byte("id: cpp\ntitle: C\ndetect: [{file: CMakeLists.txt}]\n")},
			"stacks/x.yaml":   {Data: []byte("id: x\ntitle: X\ndetect: [{file: x" + extra + "}]\n")},
		})
		if err != nil {
			t.Fatal(err)
		}
		return defs[0].Detect[0]
	}
	if m := load(""); len(m.UnlessRoot) != 1 {
		t.Errorf("an older catalog: unless_root %v, want the built-in one", m.UnlessRoot)
	}
	if m := load(", not_in: [a]"); len(m.UnlessRoot) != 0 {
		t.Errorf("a level 8 catalog: unless_root %v, want none", m.UnlessRoot)
	}
}

func TestLoadRefusesBrokenDefinitions(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"id must match the file": "id: other\ntitle: X\ndetect: [{file: x}]\n",
		"needs a marker":         "id: x\ntitle: X\ndetect: []\n",
		"file or glob, not both": "id: x\ntitle: X\ndetect: [{file: a, glob: b}]\n",
		"bad regex":              "id: x\ntitle: X\ndetect: [{file: a, contains: \"(\"}]\n",
		"bad not_in":             "id: x\ntitle: X\ndetect: [{file: a, not_in: [\"[\"]}]\n",
		"empty not_in":           "id: x\ntitle: X\ndetect: [{file: a, not_in: [\"\"]}]\n",
		"unless_root, no file":   "id: x\ntitle: X\ndetect: [{file: a, unless_root: [{contains: b}]}]\n",
		"unless_root, a path":    "id: x\ntitle: X\ndetect: [{file: a, unless_root: [{file: b/c}]}]\n",
		"unless_root, bad regex": "id: x\ntitle: X\ndetect: [{file: a, unless_root: [{file: b, contains: \"(\"}]}]\n",
		"bad source":             "id: x\ntitle: X\ndetect: [{file: a}]\nsource: [go]\n",
		"bad release":            "id: x\ntitle: X\ndetect: [{file: a}]\nrelease: ../x\n",
		"note without text":      "id: x\ntitle: X\ndetect: [{file: a}]\nlockfile_notes: [{file: a}]\n",
		"note, bad regex":        "id: x\ntitle: X\ndetect: [{file: a}]\nlockfile_notes: [{file: a, contains: \"(\", note: n}]\n",
		"unknown key":            "id: x\ntitle: X\ndetect: [{file: a}]\nlanguage: x\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fsys := fstest.MapFS{"stacks/x.yaml": {Data: []byte(body)}}
			if _, err := stacks.Load(fsys); err == nil {
				t.Fatal("want an error")
			}
		})
	}
	if defs, err := stacks.Load(fstest.MapFS{}); err != nil || defs != nil {
		t.Fatalf("no stacks/ directory is no definitions and no error: %v %v", defs, err)
	}
}

// What was built in before engine level 8 holds for the stacks of older
// catalogs; a catalog that uses a key of level 8 says it all itself.
func TestTraitsOfOlderCatalogs(t *testing.T) {
	t.Parallel()
	load := func(extra string) []stacks.Def {
		defs, err := stacks.Load(fstest.MapFS{
			"stacks/go.yaml":   {Data: []byte("id: go\ntitle: Go\ndetect: [{file: go.mod}]\n")},
			"stacks/helm.yaml": {Data: []byte("id: helm\ntitle: Helm\ndetect: [{file: Chart.yaml}]\n")},
			"stacks/ruby.yaml": {Data: []byte("id: ruby\ntitle: Ruby\ndetect: [{file: Gemfile}]\n" + extra)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return defs
	}
	old := load("")
	if g := old[0]; g.Release != "goreleaser" || !reflect.DeepEqual(g.PostUpdateOptions, []string{"gomodTidy"}) || !old[1].Infrastructure {
		t.Errorf("an older catalog lost what was built in: %+v", old)
	}
	if src := stacks.SourceExts(old); !src[".go"] || !src[".swift"] || !src[".sh"] || src[".ex"] {
		t.Errorf("an older catalog's source files: %v", src)
	}
	if n := stacks.NoteFor(old, "web/Gemfile", "gem 'x'"); n != "web/Gemfile has new gems: run `bundle install` and commit Gemfile.lock with it" {
		t.Errorf("note %q", n)
	}
	own := load("source: [.rb]\n")
	if own[0].Release != "" || own[1].Infrastructure || stacks.NoteFor(own, "Gemfile", "x") != "" {
		t.Errorf("a level 8 catalog is taken at its word: %+v", own)
	}
	if src := stacks.SourceExts(own); !src[".rb"] || !src[".sh"] || src[".go"] {
		t.Errorf("a level 8 catalog's source files: %v", src)
	}
	note := load("lockfile_notes: [{file: Gemfile, contains: 'gem ', note: run it}]\n")
	if stacks.NoteFor(note, "Gemfile", "source 'x'") != "" || stacks.NoteFor(note, "Gemfile", "gem 'x'") != "Gemfile run it" {
		t.Error("a note goes with the text it names")
	}
}
