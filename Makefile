SLT ?= ../sqllogictest/test

.PHONY: build test slt-select slt-all crash-kill crash-power bench triggers-golden

build:
	go build -o bin/strata ./cmd/strata
	go build -o bin/slt ./cmd/slt
	go build -o bin/crashtest ./cmd/crashtest

test: build
	go vet ./...
	go test ./...
	./bin/slt testdata/triggers.test

# Regenerate the trigger expectations from real SQLite (Python's sqlite3).
triggers-golden:
	python3 tools/gen_slt.py testdata/triggers.sql > testdata/triggers.test

# Needs the SQLite C library and headers (libsqlite3-dev); lives in its own
# module so stratadb itself has no dependencies.
bench:
	cd bench && go build -o ../bin/bench . && cd .. && ./bin/bench -n 20000

# SQLite's sqllogictest corpus, e.g. git clone https://github.com/gregrahn/sqllogictest ../sqllogictest
slt-select: build
	./bin/slt $(SLT)/select*.test

slt-all: build
	find $(SLT) -name '*.test' | sort | xargs ./bin/slt

crash-kill: build
	./bin/crashtest -mode kill -n 10000 -seed 2027

crash-power: build
	./bin/crashtest -mode powerloss -n 10000 -seed 2027
