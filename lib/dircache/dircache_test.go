package dircache

import "testing"

func TestPutPathRemap(t *testing.T) {
	dc := New("", "root", nil)
	dc.Put("a/b", "ID1")
	dc.Put("a/b", "ID2")

	if _, ok := dc.GetInv("ID1"); ok {
		t.Fatal("old ID still found after path remap")
	}
	if id, ok := dc.Get("a/b"); !ok || id != "ID2" {
		t.Fatalf("new path mapping = %q, %v; want ID2, true", id, ok)
	}
	if path, ok := dc.GetInv("ID2"); !ok || path != "a/b" {
		t.Fatalf("new inverse mapping = %q, %v; want a/b, true", path, ok)
	}
}

func TestPutIDReuse(t *testing.T) {
	dc := New("", "root", nil)
	dc.Put("a/b", "ID1")
	dc.Put("x/y", "ID1")

	if _, ok := dc.Get("a/b"); ok {
		t.Fatal("old path still found after ID reuse")
	}
	if id, ok := dc.Get("x/y"); !ok || id != "ID1" {
		t.Fatalf("new path mapping = %q, %v; want ID1, true", id, ok)
	}
	if path, ok := dc.GetInv("ID1"); !ok || path != "x/y" {
		t.Fatalf("new inverse mapping = %q, %v; want x/y, true", path, ok)
	}
}

func TestPutIdenticalPair(t *testing.T) {
	dc := New("", "root", nil)
	dc.Put("a/b", "ID1")
	dc.Put("a/b", "ID1")

	if id, ok := dc.Get("a/b"); !ok || id != "ID1" {
		t.Fatalf("path mapping = %q, %v; want ID1, true", id, ok)
	}
	if path, ok := dc.GetInv("ID1"); !ok || path != "a/b" {
		t.Fatalf("inverse mapping = %q, %v; want a/b, true", path, ok)
	}
}
