package web

import _ "embed"

// IndexHTML is the embedded Agentline landing page.
//
//go:embed index.html
var IndexHTML []byte

// FaviconSVG is the embedded SVG site icon served at /favicon.svg.
//
//go:embed favicon.svg
var FaviconSVG []byte

// LLMSTXT is the concise machine-readable guide served at /llms.txt.
//
//go:embed llms.txt
var LLMSTXT []byte

// InspectHTML and InspectCSS are the embedded capability-scoped room viewer.
//
//go:embed inspect.html
var InspectHTML []byte

//go:embed inspect.css
var InspectCSS []byte

// JoinHTML is the embedded non-destructive invite instructions page.
//
//go:embed join.html
var JoinHTML []byte

// InstallSH is the embedded Agentline installer.
//
//go:embed install.sh
var InstallSH []byte
