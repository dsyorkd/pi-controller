# Developing Pi Controller

This guide will walk you through setting up your local development environment for Pi-Controller.

## Prerequisites

Before you begin, ensure you have the following tools installed on your system:

*   **Go**: the version in `go.mod` (currently 1.27).
*   **Make**: A standard `make` utility.
*   **Node.js 22.12 or later**: only to build the web UI into the binary (`make ui`).
*   **Docker**: only for the container images and some tests.
*   **Git**: For version control.

## 1. Clone the Repository

Start by cloning the project repository to your local machine:

```sh
git clone https://github.com/dsyorkd/pi-controller.git
cd pi-controller
```

## 2. Install Dependencies

The project uses Go Modules to manage dependencies. You can install them using the provided Makefile target:

```sh
make deps
```
This command will download and tidy the Go modules required for the project.

## 3. Build the Binaries

You can build the `pi-controller` and `pi-agent` binaries for your local system architecture with a single command:

```sh
make build
```
The compiled binaries (`pi`, `pi-controller` and `pi-agent`, named for your OS and CPU) will be placed in the `build/` directory. A plain build has no web UI inside it; run `make ui` first to bundle one (see [Control plane](control-plane.md#web-ui)).

## 4. Run the Controller

To run the main control plane locally for development, use the `run-controller` target:

```sh
make run-controller
```
To skip the production safety defaults (TLS on, for example) while you develop, set `PI_CONTROLLER_ENVIRONMENT=development`. On first start it creates an `admin` account and writes its password to `<data_dir>/initial-admin-password`.

## 5. Run Tests

To ensure everything is working correctly, run the test suite:

```sh
make test
```
This runs every test with the race detector, so it takes a while. `make test-unit` is the quick one; `make test-all` adds the integration, security, GPIO and API suites.

## Useful Makefile Targets

The `Makefile` contains many helpful targets for development:

*   `make help`: Shows a list of all available targets and their descriptions.
*   `make build-all`: Cross-compiles the binaries for all supported platforms.
*   `make lint`: Runs the `golangci-lint` linter to check for code quality issues.
*   `make test-coverage`: Runs tests and generates an HTML coverage report.
*   `make docker`: Builds the Docker images for the controller and agent.
*   `make clean`: Removes build artifacts.