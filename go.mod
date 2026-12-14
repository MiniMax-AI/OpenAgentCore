module github.com/MiniMax-AI/OpenAgentCore

go 1.25.13

require github.com/go-sql-driver/mysql v1.9.2

require golang.org/x/text v0.41.0 // indirect

require (
	filippo.io/edwards25519 v1.1.0 // indirect
	github.com/superradcompany/microsandbox/sdk/go v0.0.0-00010101000000-000000000000
	golang.org/x/crypto v0.55.0
)

replace github.com/superradcompany/microsandbox/sdk/go => github.com/SaladDay/microsandbox/sdk/go v0.0.0-20261028082216-9f2992795029
