// Package web 打包前端资源。
package web

import (
	"crypto/sha256"
	"embed"
	"fmt"
)

//go:embed *.html *.js *.css *.svg vendor
var FS embed.FS

// Content identity also changes when a fix is deployed under the same version.
var Revision = func() string {
	hash := sha256.New()
	for _, name := range []string{"index.html", "app.js", "overview.js", "style.css"} {
		data, err := FS.ReadFile(name)
		if err != nil {
			panic(err)
		}
		hash.Write(data)
	}
	return fmt.Sprintf("%x", hash.Sum(nil)[:12])
}()
