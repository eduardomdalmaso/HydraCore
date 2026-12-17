package web

import "embed"

// Assets embeds the minimalist 2-color, 2-font WebCodecs test bench into the hydrastream binary.
//
//go:embed index.html hydra.svg css js
var Assets embed.FS
