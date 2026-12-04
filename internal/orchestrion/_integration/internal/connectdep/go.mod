// A module outside dd-trace-go's paths that creates Connect clients and
// handlers, standing in for a third-party library. otelc must rewrite call
// sites in dependencies, not only in the module being built.
module example.com/connectdep

go 1.26.0

require (
	connectrpc.com/connect v1.21.1
	google.golang.org/protobuf v1.36.12
)
