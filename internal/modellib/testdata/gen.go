//go:build ignore

// gen writes the .tar.bz2 fixtures of the modellib tests into this
// folder. Go has no bzip2 writer, so the tars are piped through the
// bzip2 command. Run it from this folder:
//
//	go run gen.go
package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

type member struct {
	name string
	kind byte
	mode int64
	body string
	link string
}

func file(name, body string) member {
	return member{name: name, kind: tar.TypeReg, mode: 0o644, body: body}
}
func prog(name, body string) member {
	return member{name: name, kind: tar.TypeReg, mode: 0o755, body: body}
}
func dir(name string) member { return member{name: name, kind: tar.TypeDir, mode: 0o755} }
func symlink(name, to string) member {
	return member{name: name, kind: tar.TypeSymlink, mode: 0o777, link: to}
}

func write(name string, members ...member) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, m := range members {
		hdr := &tar.Header{
			Name: m.name, Typeflag: m.kind, Mode: m.mode, Linkname: m.link,
			Size: int64(len(m.body)), ModTime: time.Unix(1700000000, 0), Format: tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			panic(fmt.Sprintf("%s: %v", name, err))
		}
		if _, err := tw.Write([]byte(m.body)); err != nil {
			panic(fmt.Sprintf("%s: %v", name, err))
		}
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	cmd := exec.Command("bzip2", "-9", "-c")
	cmd.Stdin = &raw
	var packed bytes.Buffer
	cmd.Stdout = &packed
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		panic(fmt.Sprintf("bzip2: %v", err))
	}
	if err := os.WriteFile(name, packed.Bytes(), 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("%s %d bytes\n", name, packed.Len())
}

func main() {
	// A speech-engine-like archive: one top folder, a program, a
	// library with a link to it, and things that are not wanted.
	write("good.tar.bz2",
		dir("pkg-1.0/"),
		dir("pkg-1.0/bin/"),
		prog("pkg-1.0/bin/tool", "#!/bin/sh\necho tool\n"),
		prog("pkg-1.0/bin/other", "#!/bin/sh\necho other\n"),
		dir("pkg-1.0/lib/"),
		file("pkg-1.0/lib/libx.so.1", "library bytes"),
		symlink("pkg-1.0/lib/libx.so", "libx.so.1"),
		dir("pkg-1.0/include/"),
		file("pkg-1.0/include/x.h", "#define X 1\n"),
		file("pkg-1.0/README", "read me\n"),
	)
	// A voice-like archive: a model, its tokens and a data folder.
	write("voice.tar.bz2",
		dir("voice-ryan/"),
		file("voice-ryan/en_US-ryan-medium.onnx", "voice model"),
		file("voice-ryan/en_US-ryan-medium.onnx.json", "{}"),
		file("voice-ryan/tokens.txt", "a 1\nb 2\n"),
		dir("voice-ryan/espeak-ng-data/"),
		file("voice-ryan/espeak-ng-data/phontab", "phonemes"),
	)
	// Each of these must be refused.
	write("dotdot.tar.bz2",
		file("pkg/ok.txt", "ok"),
		file("pkg/../../evil.txt", "evil"),
	)
	write("absolute.tar.bz2",
		file("pkg/ok.txt", "ok"),
		file("/tmp/raikada-evil.txt", "evil"),
	)
	write("symlink-escape.tar.bz2",
		file("pkg/ok.txt", "ok"),
		symlink("pkg/lib/out", "../../outside"),
	)
	write("symlink-absolute.tar.bz2",
		symlink("pkg/passwd", "/etc/passwd"),
	)
	// Each link alone stays inside; followed one through the other
	// they end outside.
	write("symlink-chain.tar.bz2",
		dir("pkg/d1/"),
		symlink("pkg/d1/up", ".."),
		symlink("pkg/sneaky", "d1/up/.."),
	)
	// The same, but what the second link names does not exist where
	// the archive is unpacked. It would exist once the folder is moved
	// one level up into its final place.
	write("symlink-chain-missing.tar.bz2",
		symlink("pkg/p/q/b", "../.."),
		symlink("pkg/p/q/r/s/t", "../../b/../../../identity.key"),
	)
	// Two links that point at each other.
	write("symlink-loop.tar.bz2",
		symlink("pkg/a", "b"),
		symlink("pkg/b", "a"),
	)
	// A file written through a link.
	write("through-link.tar.bz2",
		dir("pkg/real/"),
		symlink("pkg/alias", "real"),
		file("pkg/alias/file.txt", "through"),
	)
	write("hardlink.tar.bz2",
		file("pkg/a.txt", "a"),
		member{name: "pkg/b.txt", kind: tar.TypeLink, mode: 0o644, link: "pkg/a.txt"},
	)
	write("fifo.tar.bz2",
		file("pkg/a.txt", "a"),
		member{name: "pkg/pipe", kind: tar.TypeFifo, mode: 0o644},
	)
	write("device.tar.bz2",
		member{name: "pkg/null", kind: tar.TypeChar, mode: 0o666},
	)
	// For the member cap (the test lowers it to 5) and the size cap
	// (lowered to 1000 bytes).
	write("many.tar.bz2",
		file("pkg/1", "1"), file("pkg/2", "2"), file("pkg/3", "3"),
		file("pkg/4", "4"), file("pkg/5", "5"), file("pkg/6", "6"),
	)
	write("big.tar.bz2",
		file("pkg/small.txt", "small"),
		file("pkg/big.bin", strings.Repeat("0123456789abcdef", 256)),
	)
}
