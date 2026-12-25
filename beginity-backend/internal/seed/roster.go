package seed

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type RosterRow struct {
	Email       string
	Username    string
	DisplayName string
	Domain      string
	Region      string
	Batch       int
}

func WriteRoster(path string, accounts []Account) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if err := w.Write([]string{"email", "username", "display_name", "domain", "region", "batch"}); err != nil {
		return err
	}
	for _, a := range accounts {
		if strings.Contains(strings.ToLower(a.Email), "password") || strings.Contains(a.Email, "postgres") {
			return fmt.Errorf("refusing to write a roster row that looks like a secret")
		}
		if err := w.Write([]string{a.Email, a.Username, a.DisplayName, a.Domain, a.Region, strconv.Itoa(a.Batch)}); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

func ReadRoster(path string) ([]RosterRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, fmt.Errorf("roster %s is empty", path)
	}
	var out []RosterRow
	for i, row := range rows[1:] {
		if len(row) < 6 {
			return nil, fmt.Errorf("roster row %d: want email,username,display_name,domain,region,batch", i+2)
		}
		batch, err := strconv.Atoi(strings.TrimSpace(row[5]))
		if err != nil {
			return nil, fmt.Errorf("roster row %d: batch: %w", i+2, err)
		}
		email := strings.ToLower(strings.TrimSpace(row[0]))
		if !strings.HasPrefix(email, SeedEmailPrefix) || !strings.HasSuffix(email, SeedEmailDomain) {
			return nil, fmt.Errorf("roster row %d: email %q is not a seed email", i+2, email)
		}
		out = append(out, RosterRow{
			Email: email, Username: row[1], DisplayName: row[2], Domain: row[3], Region: row[4], Batch: batch,
		})
	}
	return out, nil
}

func RosterBatch(rows []RosterRow, batch int) []RosterRow {
	var out []RosterRow
	for _, r := range rows {
		if r.Batch == batch {
			out = append(out, r)
		}
	}
	return out
}
