// This file only keeps Go tooling (go build/test/vet ./...) out of web/,
// whose node_modules can contain Go sources. web/ holds no Go code.
module github.com/xyz0kRATOS/nex/web

go 1.26.0
