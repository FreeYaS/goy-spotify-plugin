package main

import (
	"debug/elf"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	root, out := os.Args[1], os.Args[2]
	libs := map[string]string{}
	filepath.WalkDir(root, func(p string, d os.DirEntry, e error) error {
		if e == nil && !d.IsDir() {
			libs[filepath.Base(p)] = p
		}
		return nil
	})
	os.MkdirAll(out+"/lib", 0700)
	os.MkdirAll(out+"/bin", 0700)
	done := map[string]bool{}
	var copyELF func(string, string)
	copyELF = func(src, dst string) {
		if done[dst] {
			return
		}
		done[dst] = true
		f, e := elf.Open(src)
		if e != nil {
			panic(e)
		}
		defer f.Close()
		b, e := os.ReadFile(src)
		if e != nil {
			panic(e)
		}
		if e = os.WriteFile(out+"/"+dst, b, 0700); e != nil {
			panic(e)
		}
		needs, e := f.ImportedLibraries()
		if e != nil {
			panic(e)
		}
		for _, n := range needs {
			p, ok := libs[n]
			if !ok {
				panic(n)
			}
			copyELF(p, "lib/"+n)
		}
	}
	copyELF(root+"/usr/bin/pulseaudio", "bin/pulseaudio")
	for _, name := range []string{"ld-linux-aarch64.so.1", "libpulse.so.0", "module-native-protocol-unix.so", "module-pipe-sink.so", "libproxychains.so.4", "libatomic.so.1", "libgcc_s.so.1", "librt.so.1", "libpthread.so.0", "libdl.so.2"} {
		p, ok := libs[name]
		if !ok {
			panic(name)
		}
		copyELF(p, "lib/"+name)
	}
	b, _ := json.MarshalIndent(done, "", "  ")
	os.WriteFile(out+"/files.json", b, 0600)
	fmt.Println("ELF files:", len(done))
}
