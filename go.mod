module github.com/MiniMax-AI/OpenAgentCore

go 1.25.13

require github.com/go-sql-driver/mysql v1.9.2

require golang.org/x/text v0.41.0

require rsc.io/qr v0.2.0

require (
	github.com/gogo/protobuf v1.3.2 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/larksuite/oapi-sdk-go/v3 v3.14.0
)

require (
	filippo.io/edwards25519 v1.1.0 // indirect
	github.com/superradcompany/microsandbox/sdk/go v0.0.0-00010101000000-000000000000
	golang.org/x/crypto v0.55.0
)

replace github.com/superradcompany/microsandbox/sdk/go => github.com/SaladDay/microsandbox/sdk/go v0.0.0-20261215074030-e391949950a7
