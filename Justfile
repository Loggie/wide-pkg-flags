coverprofile := "cover.out"

# List recipes
default:
    @just --list

# Run tests
[group('test')]
test:
    go test -race ./...

# Run tests with a coverage profile and print the total
[group('test')]
cover:
    go test -race -covermode=atomic -coverprofile={{coverprofile}} ./...
    go tool cover -func={{coverprofile}} | tail -n 1

# Run tests with coverage and open the annotated source in the browser
[group('test')]
cover-html: cover
    go tool cover -html={{coverprofile}}
