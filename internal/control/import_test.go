package control

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"testing"
)

func TestImportValidatesArchiveMembersBeforePublication(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	tree := importTree{root: root, uid: os.Getuid(), gid: os.Getgid()}
	for _, p := range []string{"../file", "/absolute", "dir/../file", "C:\\src", "."} {
		if safeMember(p) {
			t.Fatal(p)
		}
	}
	f, e := os.CreateTemp(t.TempDir(), "source")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if e = tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "file", Mode: 0777}); e != nil {
		t.Fatal(e)
	}
	if e = tw.Close(); e != nil {
		t.Fatal(e)
	}
	if e = gz.Close(); e != nil {
		t.Fatal(e)
	}
	if _, e = f.Seek(0, 0); e != nil {
		t.Fatal(e)
	}
	if e = tree.extract("source.tar.gz", f); e == nil {
		t.Fatal("archive link was published")
	}
	if _, e = root.Stat("link"); !os.IsNotExist(e) {
		t.Fatal(e)
	}
}
