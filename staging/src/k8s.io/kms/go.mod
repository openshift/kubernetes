// This is a generated file. Do not edit directly.

module k8s.io/kms

go 1.19

require (
	github.com/gogo/protobuf v1.3.2
	google.golang.org/grpc v1.56.3
)

require (
	github.com/golang/protobuf v1.5.4 // indirect
	golang.org/x/net v0.30.0 // indirect
	golang.org/x/sys v0.30.0 // indirect
	golang.org/x/text v0.22.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20230525234030-28d5490b6b19 // indirect
	google.golang.org/protobuf v1.33.0 // indirect
)

replace (
	golang.org/x/crypto => golang.org/x/crypto v0.24.0
	golang.org/x/net => github.com/openshift-sustaining/net v0.35.0-sec.4
	golang.org/x/sys => golang.org/x/sys v0.26.0
	golang.org/x/term => golang.org/x/term v0.25.0
	golang.org/x/text => golang.org/x/text v0.19.0
	golang.org/x/tools => golang.org/x/tools v0.24.1
	k8s.io/kms => ../kms
)
