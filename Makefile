# Версия проекта - в файле src/util/VERSION (MAJOR.MINOR.PATCH), встраивается в бинарные файлы.
BUILD_DATE := $(shell date -u +%Y-%m-%d)
LDFLAGS := -s -w -X cleanergs/util.BuildDate=$(BUILD_DATE)

all: cleanerGS cleanerGWC cleanerGSwin64.exe cleanerGWCwin64.exe

SRC = src/*.go src/util/*.go src/util/VERSION src/cleanergwc/*.go src/go.mod

cleanerGS: $(SRC)
	cd src && CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o ../cleanerGS .

cleanerGWC: $(SRC)
	cd src && CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o ../cleanerGWC ./cleanergwc

cleanerGSwin64.exe: $(SRC)
	cd src && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o ../cleanerGSwin64.exe .

cleanerGWCwin64.exe: $(SRC)
	cd src && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o ../cleanerGWCwin64.exe ./cleanergwc

version:
	@cat src/util/VERSION
