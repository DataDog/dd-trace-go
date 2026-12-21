module github.com/DataDog/dd-trace-go/v2/scripts/configinverter

go 1.26.0

require (
	github.com/DataDog/dd-trace-go/v2 v2.13.0-rc.2
	github.com/dave/jennifer v1.7.1
)

require golang.org/x/mod v0.42.0 // indirect

replace github.com/DataDog/dd-trace-go/v2 => ../..
