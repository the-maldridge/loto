package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/the-maldridge/authware/backend/apitoken"
)

// tokenFileLookup reads the apitoken file format — one line per token,
// "<sha256-hex> <identity> [group1,group2,...]" — once at startup and
// resolves tokens by digest. The file holds no usable secrets, only
// digests, so a leaked file is not a leaked credential.
func tokenFileLookup(path string) (apitoken.LookupFunc, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	type entry struct {
		identity string
		groups   map[string]struct{}
	}
	tokens := make(map[string]entry)

	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields) > 3 {
			return nil, fmt.Errorf("line %d: expected 2 or 3 fields, got %d", lineNo, len(fields))
		}
		decoded, err := hex.DecodeString(fields[0])
		if err != nil || len(decoded) != sha256.Size {
			return nil, fmt.Errorf("line %d: digest must be a 32-byte hex string", lineNo)
		}
		e := entry{identity: fields[1], groups: make(map[string]struct{})}
		if len(fields) == 3 {
			for _, g := range strings.Split(fields[2], ",") {
				if g = strings.TrimSpace(g); g != "" {
					e.groups[g] = struct{}{}
				}
			}
		}
		tokens[strings.ToLower(fields[0])] = e
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return func(_ context.Context, token string) (string, map[string]struct{}, error) {
		sum := sha256.Sum256([]byte(token))
		e, ok := tokens[hex.EncodeToString(sum[:])]
		if !ok {
			return "", nil, fmt.Errorf("unknown token")
		}
		return e.identity, e.groups, nil
	}, nil
}
