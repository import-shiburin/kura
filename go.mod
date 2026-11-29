// The module path is a placeholder until the repository has a home.
// Changing it later is `go mod edit -module <path>` plus a find/replace on imports,
// on `-coverpkg=kura/...` in the Makefile and nix/, and on .covcheck.json's keys.
module kura

go 1.26
