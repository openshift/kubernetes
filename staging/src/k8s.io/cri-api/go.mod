// This is a generated file. Do not edit directly.

module k8s.io/cri-api

go 1.19

require (
	github.com/gogo/protobuf v1.3.2
	github.com/stretchr/testify v1.8.1
	google.golang.org/grpc v1.56.3
)

require (
	github.com/davecgh/go-spew v1.1.1 // indirect
	github.com/golang/protobuf v1.5.4 // indirect
	github.com/kr/text v0.2.0 // indirect
	github.com/niemeyer/pretty v0.0.0-20200227124842-a10e7caefd8e // indirect
	github.com/pmezard/go-difflib v1.0.0 // indirect
	golang.org/x/net v0.30.0 // indirect
	golang.org/x/sys v0.30.0 // indirect
	golang.org/x/text v0.22.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20230525234030-28d5490b6b19 // indirect
	google.golang.org/protobuf v1.33.0 // indirect
	gopkg.in/check.v1 v1.0.0-20200227125254-8fa46927fb4f // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace (
	golang.org/x/crypto => golang.org/x/crypto v0.24.0
	golang.org/x/net => github.com/openshift-sustaining/net v0.35.0-sec.4
	golang.org/x/sys => golang.org/x/sys v0.26.0
	golang.org/x/term => golang.org/x/term v0.25.0
	golang.org/x/text => golang.org/x/text v0.19.0
	golang.org/x/tools => golang.org/x/tools v0.24.1
	k8s.io/cri-api => ../cri-api
)
