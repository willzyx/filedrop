.PHONY: build test install

build:
	docker build --output dist .

test:
	docker build --progress=plain --target test .

# Run as root after `make build`. Also updates an existing installation:
# running receivers are restarted on the new binary.
install:
	@test -f dist/filedrop || { echo 'dist/filedrop not found: run make build first' >&2; exit 1; }
	install -m755 dist/filedrop /usr/local/bin/filedrop
	install -m644 filedrop@.service /etc/systemd/system/filedrop@.service
	systemctl daemon-reload
	systemctl try-restart 'filedrop@*'
