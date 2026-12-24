package server

import _ "embed"

//go:embed index.html
var indexHTML string

// appCSS is generated from the Tailwind classes in index.html by `make ui-css`.
//
//go:embed app.css
var appCSS string
