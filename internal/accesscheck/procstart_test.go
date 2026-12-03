/*
Copyright 2026 Ahmad Masry.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package accesscheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// procStat is a /proc/<pid>/stat line with comm as field 2 and ticks as field
// 22, the start time.
func procStat(comm, ticks string) string {
	return "1 (" + comm + ") S 0 1 1 0 -1 4194560 2398 0 0 0 12 4 0 0 20 0 9 0 " + ticks +
		" 1300000000 9000 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0\n"
}

const procStatFile = "cpu  10 0 10 1000 0 0 0 0 0 0\nintr 0\nctxt 0\nbtime 1764583200\nprocesses 10\n"

func TestParseStartTicks(t *testing.T) {
	cases := []struct {
		name, stat string
		want       uint64
		wantErr    bool
	}{
		{name: "plain command name", stat: procStat("self-hosted-run", "123456"), want: 123456},
		{name: "command name with spaces and parentheses", stat: procStat("a) b (c ) d", "777"), want: 777},
		{name: "command name that looks like fields", stat: procStat("x) S 0 1 1 0 -1 1 2 3 4 5 6 7 8 9 10 11 12 99", "42"), want: 42},
		{name: "empty", stat: "", wantErr: true},
		{name: "no closing parenthesis", stat: "1 (runner S 0 1", wantErr: true},
		{name: "too few fields", stat: "1 (runner) S 0 1 1", wantErr: true},
		{name: "start time not a number", stat: procStat("runner", "soon"), wantErr: true},
		{name: "start time negative", stat: procStat("runner", "-5"), wantErr: true},
		{name: "start time out of range", stat: procStat("runner", "18446744073709551615"), wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseStartTicks(c.stat)
			if (err != nil) != c.wantErr || got != c.want {
				t.Fatalf("parseStartTicks = %d, %v; want %d, error %v", got, err, c.want, c.wantErr)
			}
		})
	}
}

func TestParseBootTime(t *testing.T) {
	cases := []struct {
		name, stat string
		want       int64
		wantErr    bool
	}{
		{name: "btime line", stat: procStatFile, want: 1764583200},
		{name: "no btime line", stat: "cpu  1 2 3\nintr 0\n", wantErr: true},
		{name: "btime without a value", stat: "btime\n", wantErr: true},
		{name: "btime not a number", stat: "btime yesterday\n", wantErr: true},
		{name: "btime not positive", stat: "btime 0\n", wantErr: true},
		{name: "btime with extra fields", stat: "btime 1 2\n", wantErr: true},
		{name: "empty", stat: "", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseBootTime(c.stat)
			if (err != nil) != c.wantErr || got != c.want {
				t.Fatalf("parseBootTime = %d, %v; want %d, error %v", got, err, c.want, c.wantErr)
			}
		})
	}
}

func TestRunnerStart(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "stat"), procStatFile, 0o600)
	writeFile(t, filepath.Join(dir, "1", "stat"), procStat("runner (main)", "12345"), 0o600)

	got, err := runnerStart(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Unix(1764583200, 0).Add(123*time.Second + 450*time.Millisecond)
	if !got.Equal(want) {
		t.Fatalf("runnerStart = %v, want %v", got, want)
	}

	t.Run("fails without the files", func(t *testing.T) {
		if _, err := runnerStart(filepath.Join(dir, "missing")); err == nil {
			t.Fatal("want an error")
		}
	})
	t.Run("ticks: the start of PID 1 in clock ticks, without the boot time", func(t *testing.T) {
		got, err := runnerStartTicks(dir)
		if err != nil || got != 12345 {
			t.Fatalf("runnerStartTicks = %d, %v; want 12345", got, err)
		}
		noBoot := t.TempDir()
		if err := os.Mkdir(filepath.Join(noBoot, "1"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(noBoot, "1", "stat"), procStat("runner", "777"), 0o600)
		if got, err := runnerStartTicks(noBoot); err != nil || got != 777 {
			t.Fatalf("runnerStartTicks without /proc/stat = %d, %v; want 777", got, err)
		}
	})
	t.Run("ticks: fails without the file, on a malformed stat and at tick 0", func(t *testing.T) {
		if _, err := runnerStartTicks(filepath.Join(dir, "missing")); err == nil {
			t.Fatal("want an error")
		}
		bad := t.TempDir()
		if err := os.Mkdir(filepath.Join(bad, "1"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"", "1 (runner) S 0 1", procStat("runner", "-5"), procStat("runner", "0")} {
			writeFile(t, filepath.Join(bad, "1", "stat"), s, 0o600)
			if got, err := runnerStartTicks(bad); err == nil {
				t.Fatalf("stat %q: got %d, want an error", s, got)
			}
		}
	})
	t.Run("fails on a malformed stat, without panicking", func(t *testing.T) {
		bad := t.TempDir()
		if err := os.Mkdir(filepath.Join(bad, "1"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(bad, "stat"), procStatFile, 0o600)
		for _, s := range []string{"", ")", "(", "1 ()", strings.Repeat(") ", 30)} {
			writeFile(t, filepath.Join(bad, "1", "stat"), s, 0o600)
			if _, err := runnerStart(bad); err == nil {
				t.Fatalf("stat %q: want an error", s)
			}
		}
	})
}
