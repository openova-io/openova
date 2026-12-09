// Package web is the client page of the access broker (ACC-107), served at /connect
// from the binary, with no build step. guacamole-common-js holds all.min.js of the Apache
// project's release, unchanged, with its LICENSE and NOTICE (tag 1.6.0, the version of guacd):
// https://repo1.maven.org/maven2/org/apache/guacamole/guacamole-common-js/1.6.0/guacamole-common-js-1.6.0.zip
// (SHA-256 718cde229cfa601c52ddc201afe3f3ed951b8b756957387776d0c460786f0448); TestVendoredLibrary holds the files to guacamole-common-js.sha256.
package web

import "embed"

// Files are the pages, their scripts and the library: index.html and client.js
// the client of a session, replay.html and player.js the player of a recording (ACC-112).
//
//go:embed index.html client.js replay.html player.js guacamole-common-js guacamole-common-js.sha256
var Files embed.FS
