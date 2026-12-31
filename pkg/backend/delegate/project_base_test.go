package delegate

import "testing"

func TestTaskProjectBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		task          Task
		projectRooted bool
		want          string
	}{
		{"project-rooted, in a repository", Task{WorkDir: "/work", RepoRoot: "/repo", ProjectDir: "/project"}, true, "/repo"},
		{"project-rooted, no repository", Task{WorkDir: "/work", ProjectDir: "/project"}, true, "/project"},
		{"workspace-rooted, in a repository", Task{WorkDir: "/work", RepoRoot: "/repo"}, false, "/work"},
		{"workspace-rooted, no repository", Task{WorkDir: "/work", ProjectDir: "/project"}, false, "/project"},
		{"nothing but a workspace", Task{WorkDir: "/work"}, true, "/work"},
	} {
		if got := tc.task.ProjectBase(tc.projectRooted); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
