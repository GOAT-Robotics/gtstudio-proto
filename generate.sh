#!/bin/bash
set -euo pipefail

# Pinned generator versions. Every checked-in .pb.go must come from exactly
# these, so a regeneration never mixes plugin versions. Install with:
#   protoc 31.1 (libprotoc; files record it as v6.31.1) from
#     https://github.com/protocolbuffers/protobuf/releases/tag/v31.1
#   go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.34.2
#   go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1
#   go install connectrpc.com/connect/cmd/protoc-gen-connect-go@v1.19.1
# protoc-gen-go v1.34.2 output runs on the google.golang.org/protobuf runtime
# required in go.mod (any v1.34.2 or later).
PROTOC_VERSION="libprotoc 31.1"
PROTOC_GEN_GO_VERSION="protoc-gen-go v1.34.2"
PROTOC_GEN_GO_GRPC_VERSION="protoc-gen-go-grpc 1.5.1"
PROTOC_GEN_CONNECT_GO_VERSION="1.19.1"

check_version() {
    local tool="$1" want="$2" got
    got="$("$tool" --version 2>&1 || true)"
    if [ "$got" != "$want" ]; then
        echo "error: $tool reports '$got', want '$want'" >&2
        exit 1
    fi
}
check_version protoc "$PROTOC_VERSION"
check_version protoc-gen-go "$PROTOC_GEN_GO_VERSION"
check_version protoc-gen-go-grpc "$PROTOC_GEN_GO_GRPC_VERSION"
check_version protoc-gen-connect-go "$PROTOC_GEN_CONNECT_GO_VERSION"

RCC_PROTO="./protos/rcc/v1/rcc.proto"
FLEET_MANAGER_PROTO="./protos/fleet_manager/v1/fleet_manager.proto"
SHELL_PROTO="./protos/shell/v1/shell.proto"

# Remove existing Go files
rm -rf ./protos/v1

# Create new directory
mkdir ./protos/v1

# Generates Go files for GT Studio from the rcc.proto file
protoc --go_out=. --go-grpc_out=. $RCC_PROTO
echo "Processing $RCC_PROTO file.."

# Node SDK generation removed (deprecated)

# Generates Go files for GT Studio - Agent from the agent.proto file (deprecated)

# Generates Go files for GT Studio - Fleet Manager from the fleet_manager.proto file
protoc --go_out=. --go-grpc_out=. $FLEET_MANAGER_PROTO
echo "Processing $FLEET_MANAGER_PROTO file.."

# Generates Go files for the GT Studio shell (browser <-> backend, gRPC-Web / Connect).
protoc --go_out=. --connect-go_out=. $SHELL_PROTO
echo "Processing $SHELL_PROTO file.."

# Loops over all the model files and creates both Go and Python files
for f in ./protos/model/v1/*.proto
do
    protoc --go_out=. --go-grpc_out=. $f
    # python3 -m grpc_tools.protoc -I. --python_out=$HOME/robotix-agent/node --grpc_python_out=$HOME/robotix-agent/node $f

    echo "Processing $f file.."
done

# Move generated Go files to ./protos/v1/
mv ./github.com/GOAT-Robotics/gtstudio-proto/protos/v1/* ./protos/v1/

# remove the github.com directory
rm -rf ./github.com/

echo "### Protobuf files generated successfully ###"
