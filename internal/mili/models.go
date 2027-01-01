package mili

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	modelsBaseURL = "https://huggingface.co/kevinzhow/mili-tts/resolve/v0.3.3"
	// DefaultModelsDir is the single default models directory, relative to the process cwd.
	DefaultModelsDir = "models/mili"
)

// ModelFileNames are the fixed flat model files expected in Config.ModelsDir.
var ModelFileNames = []string{
	"trunk.gguf",
	"yomi.gguf",
	"suqing.film.gguf",
	"linxi.film.gguf",
	"luchuan.film.gguf",
}

// ModelAsset describes one pinned download (model weights or license documents).
type ModelAsset struct {
	Name       string
	RemotePath string
	SHA256     string
	Size       int64
	IsModel    bool
}

// ModelAssets is the pinned mili-tts v0.3.3 asset manifest.
// Keep in sync with scripts/fetch-mili-models.sh and DESIGN.md.
var ModelAssets = []ModelAsset{
	{Name: "trunk.gguf", RemotePath: "mili-tts-zh-en/mili-tts-zh-en-v0.3.0-trunk-pn1p0-q8_0.gguf", SHA256: "7d906c8c849f80d1bec8a5b61e368c3bcbd0ac3d2d1cdcf8dfcf5fe550d3b5a6", Size: 5067648, IsModel: true},
	{Name: "yomi.gguf", RemotePath: "mili-yomi-zh/mili-yomi-zh-q8_0.gguf", SHA256: "3b0047ca00e52fbb7b19c74f8d8ccabff23720aa92dfbd1479df695614a54003", Size: 3003648, IsModel: true},
	{Name: "suqing.film.gguf", RemotePath: "mili-tts-zh-en/mili-tts-zh-en-v0.3.0-suqing-pn1p0-q8_0.film.gguf", SHA256: "0bda8bbb64a0ef5a8d24eca13f08332145273f5da3faa57625a42e9263547c08", Size: 128992, IsModel: true},
	{Name: "linxi.film.gguf", RemotePath: "mili-tts-zh-en/mili-tts-zh-en-v0.3.0-linxi-pn1p0-q8_0.film.gguf", SHA256: "7165b0314f631c36df56e6b89367e212087c939e13638d444d749d0fd1bae85b", Size: 128992, IsModel: true},
	{Name: "luchuan.film.gguf", RemotePath: "mili-tts-zh-en/mili-tts-zh-en-v0.3.0-luchuan-pn1p0-q8_0.film.gguf", SHA256: "6e58988e787758a763e47332b47d80ca2c78d8492eabbaed4d6e4835bc118df6", Size: 128992, IsModel: true},
	{Name: "LICENSE", RemotePath: "LICENSE", SHA256: "36dbd4235ba07efde1f88e70f553403b04a0d964892d21afbcdb28f41bcd3bd8", Size: 11341},
	{Name: "NOTICE", RemotePath: "NOTICE", SHA256: "a49cf9ba2ff0249e71faa63bed4ac61d17a9403c553724c81cde0e73b41b2533", Size: 1833},
}

// ResolveModelsDir returns explicit if non-empty, else the single default ./models/mili.
func ResolveModelsDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return DefaultModelsDir
}

func modelAssets() []ModelAsset {
	out := make([]ModelAsset, 0, len(ModelFileNames))
	for _, asset := range ModelAssets {
		if asset.IsModel {
			out = append(out, asset)
		}
	}
	return out
}

// VerifyModels checks the pinned model files in dir (existence, size and SHA256).
func VerifyModels(dir string) error {
	return verifyAssets(dir, modelAssets())
}

func verifyAssets(dir string, assets []ModelAsset) error {
	for _, asset := range assets {
		path := filepath.Join(dir, asset.Name)
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("缺少模型文件 %s：%w", path, err)
		}
		if info.IsDir() {
			return fmt.Errorf("模型路径不是文件：%s", path)
		}
		if asset.Size > 0 && info.Size() != asset.Size {
			return fmt.Errorf("模型文件大小不符 %s：got %d want %d", path, info.Size(), asset.Size)
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return err
		}
		if !strings.EqualFold(sum, asset.SHA256) {
			return fmt.Errorf("模型文件 SHA256 不符 %s：got %s want %s", path, sum, asset.SHA256)
		}
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DownloadModels downloads and SHA256-verifies the pinned models + LICENSE/NOTICE into dir.
func DownloadModels(ctx context.Context, dir string, progress io.Writer) error {
	return downloadAssets(ctx, modelsBaseURL, ModelAssets, dir, progress)
}

func downloadAssets(ctx context.Context, baseURL string, assets []ModelAsset, dir string, progress io.Writer) error {
	if dir == "" {
		return errors.New("models 目录不能为空")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建模型目录失败：%w", err)
	}
	if progress == nil {
		progress = io.Discard
	}
	client := &http.Client{Timeout: 3 * time.Minute}
	for _, asset := range assets {
		outPath := filepath.Join(dir, asset.Name)
		if err := verifySingleAsset(outPath, asset); err == nil {
			fmt.Fprintf(progress, "已存在且校验通过：%s\n", outPath)
			continue
		}
		fmt.Fprintf(progress, "下载 %s ...\n", asset.Name)
		if err := downloadAsset(ctx, client, strings.TrimRight(baseURL, "/")+"/"+strings.TrimLeft(asset.RemotePath, "/"), outPath, asset); err != nil {
			return err
		}
		fmt.Fprintf(progress, "完成：%s (%d bytes)\n", outPath, asset.Size)
	}
	fmt.Fprintf(progress, "mili 模型已就绪：%s\n", dir)
	return nil
}

func verifySingleAsset(path string, asset ModelAsset) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() || (asset.Size > 0 && info.Size() != asset.Size) {
		return fmt.Errorf("size mismatch")
	}
	sum, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(sum, asset.SHA256) {
		return fmt.Errorf("sha256 mismatch")
	}
	return nil
}

func downloadAsset(ctx context.Context, client *http.Client, url, outPath string, asset ModelAsset) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("构造下载请求失败 %s：%w", asset.Name, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("下载 %s 失败：%w", asset.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载 %s 失败：HTTP %s", asset.Name, resp.Status)
	}
	dir := filepath.Dir(outPath)
	tmp, err := os.CreateTemp(dir, "."+asset.Name+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败：%w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	h := sha256.New()
	var body io.Reader = resp.Body
	if asset.Size > 0 {
		// Bound reads so a broken/malicious response cannot fill the disk before hash rejection.
		body = io.LimitReader(resp.Body, asset.Size+1)
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), body)
	if err != nil {
		return fmt.Errorf("下载 %s 失败：%w", asset.Name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", asset.Name, err)
	}
	if asset.Size > 0 && n != asset.Size {
		return fmt.Errorf("%s 大小不符：got %d want %d", asset.Name, n, asset.Size)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sum, asset.SHA256) {
		return fmt.Errorf("%s SHA256 不符：got %s want %s", asset.Name, sum, asset.SHA256)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("设置权限失败 %s：%w", asset.Name, err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return fmt.Errorf("保存 %s 失败：%w", asset.Name, err)
	}
	cleanup = false
	return nil
}

// Fingerprint over library hash + model/dictionary files.
func fingerprintWithLib(libHash string, paths []string) (string, error) {
	h := sha256.New()
	if _, err := io.WriteString(h, "lib="+libHash+"\x00"); err != nil {
		return "", err
	}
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
