package ftsutil

import "testing"

func TestSpaceCJKRunsAndQueries(t *testing.T) {
	if got, want := SpaceCJKRuns("GLM模型v2测试"), "GLM 模 型 v2 测 试"; got != want {
		t.Fatalf("SpaceCJKRuns = %q, want %q", got, want)
	}
	if got, want := OrQuery("会话 翻页 bug"), `"会" OR "话" OR "翻" OR "页" OR "bug"`; got != want {
		t.Fatalf("OrQuery = %q, want %q", got, want)
	}
	if got, want := PrefixOrQuery("session 翻页"), `"session"* OR "翻" OR "页"`; got != want {
		t.Fatalf("PrefixOrQuery = %q, want %q", got, want)
	}
	if got, want := SafeAndQuery(`a"b`), `"a""b"`; got != want {
		t.Fatalf("SafeAndQuery quote escape = %q, want %q", got, want)
	}
	if got, want := OrQuery("   "), `""`; got != want {
		t.Fatalf("OrQuery blank = %q, want %q", got, want)
	}
}
