.PHONY: build test

build:
	docker build --output dist .

test:
	docker build --progress=plain --target test .
