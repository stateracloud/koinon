// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // npm's shasum and Maven's .sha1 files are SHA-1 by their formats; nothing here trusts it
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"
)

// The packages of the other package managers that ADR 0139 names (decision 13, slice 3: "normal commands work"):
// npm, Go, Cargo and Maven, each one small package whose code holds the marker of its ecosystem. Each is served at
// the address form the real registry uses, under a path prefix, so a client points at https://<host>/<prefix>:
//
//	npm    GET /npm/koinon-e2e-hello                     the packument
//	       GET /npm/koinon-e2e-hello/-/<tarball>         the package (npm pack layout, gzip tar under package/)
//	Go     GET /go/hello?go-get=1                        the go-import meta tag: module <host>/go/hello, "mod" from /goproxy
//	       GET /goproxy/<host>/go/hello/@v/{list,v1.0.0.info,v1.0.0.mod,v1.0.0.zip}   the module proxy protocol
//	Cargo  GET /cargo/index/config.json                  the sparse index config; dl is /cargo/api/v1/crates
//	       GET /cargo/index/ko/in/koinon-e2e-hello        the index entry
//	       GET /cargo/api/v1/crates/koinon-e2e-hello/1.0.0/download   the .crate (gzip tar)
//	Maven  GET /maven2/dev/koinon/e2e/koinon-e2e-hello/{maven-metadata.xml,1.0.0/<artifact>.{pom,jar}[.sha1]}
//
// A client of the private role must send the login (private.go). The Go module needs GOPRIVATE or GONOSUMDB for
// <host>, as each module that the public checksum database does not know.
const (
	// NPMMarker, GoMarker, CargoMarker and MavenMarker are in the code of each package.
	NPMMarker   = "koinon-e2e-npm-installed"
	GoMarker    = "koinon-e2e-go-installed"
	CargoMarker = "koinon-e2e-cargo-installed"
	MavenMarker = "koinon-e2e-maven-installed"

	pkgName    = "koinon-e2e-hello" // the npm, Cargo and Maven name
	pkgVersion = "1.0.0"
	goVersion  = "v" + pkgVersion
	mavenGroup = "dev/koinon/e2e"
)

// fileTime is the time of each file in each archive, so an archive is the same bytes in each run.
var fileTime = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

type archFile struct{ name, body string }

func registerPackages(mux *http.ServeMux, host string) error {
	if err := registerNPM(mux, host); err != nil {
		return err
	}
	if err := registerGo(mux, host); err != nil {
		return err
	}
	if err := registerCargo(mux, host); err != nil {
		return err
	}
	return registerMaven(mux)
}

func serveBytes(mux *http.ServeMux, path, contentType string, body []byte) {
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	})
}

func registerNPM(mux *http.ServeMux, host string) error {
	tarball := pkgName + "-" + pkgVersion + ".tgz"
	tgz, err := tarGz([]archFile{
		{"package/package.json", fmt.Sprintf(`{"name":%q,"version":%q,"main":"index.js"}`+"\n", pkgName, pkgVersion)},
		{"package/index.js", "module.exports = " + fmt.Sprintf("%q", NPMMarker) + ";\n"},
	})
	if err != nil {
		return err
	}
	s1 := sha1.Sum(tgz) //nolint:gosec // npm's shasum field is SHA-1
	s512 := sha512.Sum512(tgz)
	packument := fmt.Sprintf(`{"name":%q,"dist-tags":{"latest":%q},"time":{%q:"2020-01-01T00:00:00.000Z"},"versions":{%q:`+
		`{"name":%q,"version":%q,"main":"index.js","dist":{"tarball":%q,"shasum":%q,"integrity":%q}}}}`+"\n",
		pkgName, pkgVersion, pkgVersion, pkgVersion, pkgName, pkgVersion,
		"https://"+host+"/npm/"+pkgName+"/-/"+tarball, hex.EncodeToString(s1[:]), "sha512-"+base64.StdEncoding.EncodeToString(s512[:]))
	serveBytes(mux, "/npm/"+pkgName, "application/json", []byte(packument))
	serveBytes(mux, "/npm/"+pkgName+"/-/"+tarball, "application/octet-stream", tgz)
	return nil
}

func registerGo(mux *http.ServeMux, host string) error {
	mod := host + "/go/hello"
	gomod := "module " + mod + "\n\ngo 1.21\n"
	prefix := mod + "@" + goVersion + "/"
	zipped, err := zipFiles([]archFile{
		{prefix + "go.mod", gomod},
		{prefix + "hello.go", "package hello\n\n// Marker is the marker of the bench's Go module.\nconst Marker = " + fmt.Sprintf("%q", GoMarker) + "\n"},
	})
	if err != nil {
		return err
	}
	mux.HandleFunc("GET /go/hello", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<!DOCTYPE html>\n<html><head><meta name=\"go-import\" content=\"%s mod https://%s/goproxy\"></head></html>\n", mod, host)
	})
	base := "/goproxy/" + mod + "/@v/"
	serveBytes(mux, base+"list", "text/plain; charset=utf-8", []byte(goVersion+"\n"))
	serveBytes(mux, base+goVersion+".info", "application/json", []byte(fmt.Sprintf(`{"Version":%q,"Time":"2020-01-01T00:00:00Z"}`+"\n", goVersion)))
	serveBytes(mux, base+goVersion+".mod", "text/plain; charset=utf-8", []byte(gomod))
	serveBytes(mux, base+goVersion+".zip", "application/zip", zipped)
	return nil
}

func registerCargo(mux *http.ServeMux, host string) error {
	dir := pkgName + "-" + pkgVersion + "/"
	crate, err := tarGz([]archFile{
		{dir + "Cargo.toml", fmt.Sprintf("[package]\nname = %q\nversion = %q\nedition = \"2021\"\n", pkgName, pkgVersion)},
		{dir + "src/lib.rs", "pub const MARKER: &str = " + fmt.Sprintf("%q", CargoMarker) + ";\n"},
	})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(crate)
	serveBytes(mux, "/cargo/index/config.json", "application/json",
		[]byte(fmt.Sprintf(`{"dl":%q}`+"\n", "https://"+host+"/cargo/api/v1/crates")))
	serveBytes(mux, "/cargo/index/"+cargoIndexPath(pkgName), "text/plain; charset=utf-8",
		[]byte(fmt.Sprintf(`{"name":%q,"vers":%q,"deps":[],"cksum":%q,"features":{},"yanked":false}`+"\n", pkgName, pkgVersion, hex.EncodeToString(sum[:]))))
	serveBytes(mux, "/cargo/api/v1/crates/"+pkgName+"/"+pkgVersion+"/download", "application/gzip", crate)
	return nil
}

// cargoIndexPath is the path of a crate in a Cargo index (the Cargo book, "Index format"): 1/, 2/, 3/<first>/,
// or <first two>/<next two>/ by the length of the name.
func cargoIndexPath(name string) string {
	switch len(name) {
	case 1:
		return "1/" + name
	case 2:
		return "2/" + name
	case 3:
		return "3/" + name[:1] + "/" + name
	default:
		return name[:2] + "/" + name[2:4] + "/" + name
	}
}

func registerMaven(mux *http.ServeMux) error {
	group := "dev.koinon.e2e"
	pom := fmt.Sprintf("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<project xmlns=\"http://maven.apache.org/POM/4.0.0\">\n"+
		"  <modelVersion>4.0.0</modelVersion>\n  <groupId>%s</groupId>\n  <artifactId>%s</artifactId>\n  <version>%s</version>\n"+
		"  <packaging>jar</packaging>\n</project>\n", group, pkgName, pkgVersion)
	jar, err := zipFiles([]archFile{
		{"META-INF/MANIFEST.MF", "Manifest-Version: 1.0\r\nCreated-By: koinon-fakepublic\r\n\r\n"},
		{"koinon-e2e-marker.txt", MavenMarker + "\n"},
	})
	if err != nil {
		return err
	}
	meta := fmt.Sprintf("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<metadata>\n  <groupId>%s</groupId>\n  <artifactId>%s</artifactId>\n"+
		"  <versioning>\n    <latest>%s</latest>\n    <release>%s</release>\n    <versions><version>%s</version></versions>\n"+
		"    <lastUpdated>20200101000000</lastUpdated>\n  </versioning>\n</metadata>\n", group, pkgName, pkgVersion, pkgVersion, pkgVersion)
	dir := "/maven2/" + mavenGroup + "/" + pkgName + "/"
	for path, body := range map[string][]byte{
		dir + "maven-metadata.xml":                                   []byte(meta),
		dir + pkgVersion + "/" + pkgName + "-" + pkgVersion + ".pom": []byte(pom),
		dir + pkgVersion + "/" + pkgName + "-" + pkgVersion + ".jar": jar,
	} {
		sum := sha1.Sum(body) //nolint:gosec // Maven's .sha1 checksum files are SHA-1
		ct := "application/xml"
		if bytes.HasPrefix(body, []byte("PK")) {
			ct = "application/java-archive"
		}
		serveBytes(mux, path, ct, body)
		serveBytes(mux, path+".sha1", "text/plain; charset=utf-8", []byte(hex.EncodeToString(sum[:])))
	}
	return nil
}

func tarGz(files []archFile) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = fileTime
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), ModTime: fileTime, Typeflag: tar.TypeReg}); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func zipFiles(files []archFile) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: fileTime})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
