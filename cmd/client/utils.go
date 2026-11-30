package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/pflag"

	"github.com/knight42/krelay/pkg/resolve"
)

func copyBuffer(b []byte) []byte {
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

func validateFields(fields []string) error {
	if len(fields) < 2 {
		return fmt.Errorf("invalid syntax")
	}

	resourceParts := strings.Split(fields[0], "/")
	if len(resourceParts) > 2 {
		return fmt.Errorf("unknown resource: %q", fields[0])
	}

	_, _, err := resolve.StaticAddr(fields[0])
	return err
}

type target struct {
	resource  string
	ports     []string
	namespace string
	lisAddr   string
}

func parseTargetsFile(r io.Reader, defaultNamespace, defaultListenAddr string) ([]target, error) {
	fs := pflag.NewFlagSet("targets", pflag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		ns         string
		listenAddr string
	)

	fs.StringVarP(&ns, "namespace", "n", defaultNamespace, "namespace")
	fs.StringVarP(&listenAddr, "address", "l", defaultListenAddr, "listen address")

	s := bufio.NewScanner(r)
	var ret []target
	lineNo := 0

	for s.Scan() {
		lineNo++
		line := strings.TrimSpace(s.Text())
		if len(line) == 0 || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") {
			continue
		}

		fields := strings.Fields(line)
		// We need to reset the state before parsing the next line
		ns = defaultNamespace
		listenAddr = defaultListenAddr
		err := fs.Parse(fields)
		if err != nil {
			return nil, fmt.Errorf("line: %d: %w", lineNo, err)
		}
		remain := fs.Args()
		err = validateFields(remain)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		ret = append(ret, target{
			resource:  remain[0],
			ports:     remain[1:],
			namespace: ns,
			lisAddr:   listenAddr,
		})
	}
	return ret, nil
}

type bytesReader struct {
	r   io.Reader
	buf []byte
}

func (b *bytesReader) ReadBytes(n int) ([]byte, error) {
	_, err := io.ReadFull(b.r, b.buf[:n])
	if err != nil {
		return nil, err
	}
	return b.buf[:n], nil
}

func (b *bytesReader) ReadUint16() (uint16, error) {
	data, err := b.ReadBytes(2)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(data), nil
}

func (b *bytesReader) ReadString() ([]byte, error) {
	data, err := b.ReadBytes(1)
	if err != nil {
		return nil, err
	}
	length := int(data[0])
	return b.ReadBytes(length)
}
