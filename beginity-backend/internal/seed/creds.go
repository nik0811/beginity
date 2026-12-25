package seed

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Creds holds runtime secrets. Never log these values.
type Creds struct {
	DatabaseURL      string
	MediaDatabaseURL string
	S3Endpoint       string
	S3Bucket         string
	S3AccessKey      string
	S3SecretKey      string
}

func LoadCreds(ctx context.Context, live bool, kubeContext, namespace string) (Creds, func(), error) {
	cleanup := func() {}
	c := Creds{
		DatabaseURL:      firstEnv("MIGRATION_DATABASE_URL", "DATABASE_URL"),
		MediaDatabaseURL: firstEnv("MEDIA_MIGRATION_DATABASE_URL", "MEDIA_DATABASE_URL"),
		S3Endpoint:       firstEnv("S3_ENDPOINT", "MEDIA_S3_ENDPOINT"),
		S3Bucket:         firstEnv("S3_BUCKET", "MEDIA_S3_BUCKET"),
		S3AccessKey:      firstEnv("S3_ACCESS_KEY_ID", "MEDIA_S3_ACCESS_KEY_ID"),
		S3SecretKey:      firstEnv("S3_SECRET_ACCESS_KEY", "MEDIA_S3_SECRET_ACCESS_KEY"),
	}
	if live {
		if kubeContext == "" {
			kubeContext = LiveContext
		}
		if namespace == "" {
			namespace = LiveNamespace
		}
		secret, err := readClusterSecret(ctx, kubeContext, namespace, LiveSecret)
		if err != nil {
			return Creds{}, cleanup, err
		}
		if c.DatabaseURL == "" {
			c.DatabaseURL = firstNonEmpty(secret["MIGRATION_DATABASE_URL"], secret["DATABASE_URL"])
		}
		if c.MediaDatabaseURL == "" {
			c.MediaDatabaseURL = firstNonEmpty(secret["MEDIA_MIGRATION_DATABASE_URL"], secret["MEDIA_DATABASE_URL"])
		}
		if c.S3Bucket == "" {
			c.S3Bucket = secret["S3_BUCKET"]
		}
		if c.S3AccessKey == "" {
			c.S3AccessKey = firstNonEmpty(secret["S3_ACCESS_KEY_ID"], secret["MEDIA_S3_ACCESS_KEY_ID"])
		}
		if c.S3SecretKey == "" {
			c.S3SecretKey = firstNonEmpty(secret["S3_SECRET_ACCESS_KEY"], secret["MEDIA_S3_SECRET_ACCESS_KEY"])
		}
		pgPort, stopPG, err := portForward(ctx, kubeContext, namespace, PostgresService, 5432)
		if err != nil {
			return Creds{}, cleanup, fmt.Errorf("port-forward postgres: %w", err)
		}
		s3Port, stopS3, err := portForward(ctx, kubeContext, namespace, SeaweedService, 8333)
		if err != nil {
			stopPG()
			return Creds{}, cleanup, fmt.Errorf("port-forward seaweedfs: %w", err)
		}
		cleanup = func() {
			stopS3()
			stopPG()
		}
		c.DatabaseURL = rewriteHost(c.DatabaseURL, "127.0.0.1", pgPort)
		c.MediaDatabaseURL = rewriteHost(c.MediaDatabaseURL, "127.0.0.1", pgPort)
		c.S3Endpoint = fmt.Sprintf("http://127.0.0.1:%d", s3Port)
	}
	if c.DatabaseURL == "" {
		return Creds{}, cleanup, fmt.Errorf("database URL missing: set DATABASE_URL or MIGRATION_DATABASE_URL, or pass --live to read the cluster secret")
	}
	return c, cleanup, nil
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func readClusterSecret(ctx context.Context, kubeContext, namespace, name string) (map[string]string, error) {
	keys := []string{
		"DATABASE_URL", "MIGRATION_DATABASE_URL", "MEDIA_DATABASE_URL", "MEDIA_MIGRATION_DATABASE_URL",
		"S3_BUCKET", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY", "MEDIA_S3_ACCESS_KEY_ID", "MEDIA_S3_SECRET_ACCESS_KEY",
	}
	out := map[string]string{}
	for _, key := range keys {
		cmd := exec.CommandContext(ctx, "kubectl", "--context", kubeContext, "-n", namespace, "get", "secret", name, "-o", "jsonpath={.data."+key+"}")
		raw, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("read cluster secret key %s: kubectl failed", key)
		}
		if len(raw) == 0 {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, fmt.Errorf("decode cluster secret key %s", key)
		}
		out[key] = string(decoded)
	}
	if out["DATABASE_URL"] == "" && out["MIGRATION_DATABASE_URL"] == "" {
		return nil, fmt.Errorf("cluster secret %s/%s has no database URL", namespace, name)
	}
	return out, nil
}

func portForward(ctx context.Context, kubeContext, namespace, service string, remotePort int) (int, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, err
	}
	local := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cmd := exec.CommandContext(ctx, "kubectl", "--context", kubeContext, "-n", namespace, "port-forward", "--address", "127.0.0.1", "svc/"+service, fmt.Sprintf("%d:%d", local, remotePort))
	logf, _ := os.OpenFile("/tmp/seed-port-forward.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if logf != nil {
		cmd.Stdout = logf
		cmd.Stderr = logf
	}
	if err := cmd.Start(); err != nil {
		if logf != nil {
			_ = logf.Close()
		}
		return 0, nil, err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", local), 300*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return local, func() {
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
				if logf != nil {
					_ = logf.Close()
				}
			}, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	if logf != nil {
		_ = logf.Close()
	}
	return 0, nil, fmt.Errorf("timed out waiting for port-forward of %s", service)
}

func rewriteHost(raw, host string, port int) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Host = fmt.Sprintf("%s:%d", host, port)
	return u.String()
}
