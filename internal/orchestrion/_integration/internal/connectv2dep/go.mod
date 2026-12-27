// A module outside dd-trace-go's paths that creates connect v2 servers and
// clients, standing in for a third-party library. otelc must instrument call
// sites in dependencies, not only in the module being built.
module example.com/connectv2dep

go 1.26.0

require connectrpc.com/connect/v2 v2.0.0
