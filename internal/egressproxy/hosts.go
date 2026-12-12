package egressproxy

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// ReadHosts reads an allow-list file: one host per line, with blank lines and
// `#` comments ignored. A missing file is an error, not an empty list: a
// deployment that forgot its ConfigMap must fail instead of starting open.
func ReadHosts(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read allowed hosts: %w", err)
	}
	defer file.Close()

	var hosts []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		hosts = append(hosts, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read allowed hosts %s: %w", path, err)
	}
	return hosts, nil
}
