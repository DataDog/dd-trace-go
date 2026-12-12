// A module outside dd-trace-go's paths that creates opensearch-go clients,
// standing in for a third-party library. otelc must instrument call sites in
// dependencies, not only in the module being built.
module example.com/opensearchdep

go 1.26.0

require github.com/opensearch-project/opensearch-go/v4 v4.7.3

require golang.org/x/sync v0.22.0 // indirect
