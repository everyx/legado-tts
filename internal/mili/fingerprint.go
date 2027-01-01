package mili

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return filepath.Join(dir, name)
}

func fingerprintFiles(paths []string) (string, error) {
	h := sha256.New()
	for _, path := range paths {
		if _, err := io.WriteString(h, filepath.Base(path)+"\x00"); err != nil {
			return "", err
		}
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("计算 mili 指纹失败：%w", err)
		}
		if _, err := io.Copy(h, f); err != nil {
			_ = f.Close()
			return "", fmt.Errorf("计算 mili 指纹失败：%w", err)
		}
		if err := f.Close(); err != nil {
			return "", fmt.Errorf("计算 mili 指纹失败：%w", err)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}
