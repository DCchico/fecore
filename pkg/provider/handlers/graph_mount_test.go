package handlers

import "testing"

func TestReadOnlyGraphMountStaysAbsentWithoutASource(t *testing.T) {
	if _, ok := readOnlyGraphMount(map[string]string{}); ok {
		t.Fatal("an ordinary function gained a graph mount")
	}
}

func TestReadOnlyGraphMountIsReadOnly(t *testing.T) {
	mount, ok := readOnlyGraphMount(map[string]string{"BFS_GRAPH_SRC": "/var/lib/fecore-graphs/cit-Patents"})
	if !ok || mount.Source != "/var/lib/fecore-graphs/cit-Patents" || mount.Destination != "/app/datasets/cit-Patents" {
		t.Fatalf("mount %+v ok=%t", mount, ok)
	}
	if len(mount.Options) != 2 || mount.Options[1] != "ro" {
		t.Fatalf("options %v", mount.Options)
	}
}

func TestReadOnlyGraphMountRejectsARelativeSource(t *testing.T) {
	if _, ok := readOnlyGraphMount(map[string]string{"BFS_GRAPH_SRC": "cit-Patents"}); ok {
		t.Fatal("relative source was accepted")
	}
}
