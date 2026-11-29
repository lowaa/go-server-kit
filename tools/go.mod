// Pins go-quality, and through it every linter and scanner, so none of them
// is a dependency of the library. Dependabot moves only this pin.
module github.com/lowaa/go-server-kit/tools

go 1.27.4

tool github.com/lowaa/go-quality/cmd/ratchet

require (
	github.com/lowaa/go-quality v0.1.2 // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/tools v0.52.0 // indirect
)
