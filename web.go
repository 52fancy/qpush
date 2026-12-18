package main

import "embed"

// webFiles embeds the single-page web UI stored in the web directory.
//
//go:embed web/index.html web/app.css web/app.js
var webFiles embed.FS
