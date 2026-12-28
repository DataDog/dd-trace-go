// A module outside dd-trace-go's paths that calls an aerospike client,
// standing in for a third-party library. otelc must instrument call sites in
// dependencies, not only in the module being built.
module example.com/aerospikedep

go 1.26.0

require github.com/aerospike/aerospike-client-go/v7 v7.10.2

require (
	github.com/yuin/gopher-lua v1.1.1 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260706201446-f0a921348800 // indirect
	google.golang.org/grpc v1.84.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)
