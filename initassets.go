package minerva

import "embed"

// InitAssets holds the files `minerva init` unpacks into a private temporary directory:
// the installer, the pinned oMLX profiles and the synthetic demo conversation.
//
//go:embed install/install.sh testdata/embedding/bge-m3-omlx.example.json testdata/rerank/bge-reranker-omlx.example.json testdata/demo
var InitAssets embed.FS
