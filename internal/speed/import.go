package speed

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/sidun-av/steady/internal/store"
)

// Imported says what became of a file.
type Imported struct {
	Rows  int // of results
	Taken int // entered now
}

// Import brings in results measured by something else, one per line:
// unix_seconds,down_bits,up_bits,ping_ms. An empty or zero number is not
// known. A first line of names is skipped. Steady must not be running.
func Import(in io.Reader, dir string, st *store.Store, now time.Time) (Imported, error) {
	var res Imported
	values := map[string][]store.Value{}
	rows := map[string][]int{} // of which row each value is
	var newest *Result
	r := csv.NewReader(in)
	r.FieldsPerRecord = 4
	r.TrimLeadingSpace = true
	for line := 1; ; line++ {
		f, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, err
		}
		sec, err := strconv.ParseInt(strings.TrimPrefix(f[0], "\ufeff"), 10, 64)
		if err != nil || sec <= 0 || sec > 1e11 {
			if line == 1 {
				continue // the names of the columns
			}
			return res, fmt.Errorf("line %d: %q is not a time in unix seconds", line, f[0])
		}
		at := time.Unix(sec, 0)
		x := Result{At: at.UnixMilli()}
		for i, p := range []**float64{&x.Down, &x.Up, &x.Ping} {
			s := strings.TrimSpace(f[i+1])
			if s == "" {
				continue
			}
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return res, fmt.Errorf("line %d: %q is not a number", line, s)
			}
			if v > 0 && v < 1e15 { // also refuses NaN and infinity
				*p = &v
			}
		}
		for k, v := range x.values() {
			if v != nil {
				values[k] = append(values[k], store.Value{At: at, V: *v})
				rows[k] = append(rows[k], res.Rows)
			}
		}
		res.Rows++
		if (x.Down != nil || x.Up != nil) && !at.After(now) && (newest == nil || x.At > newest.At) {
			newest = &x
		}
	}
	if res.Rows == 0 {
		return res, errors.New("no results in the file")
	}
	taken := map[int]bool{}
	for _, k := range Series {
		ok, err := st.Import("speed."+k, store.Sparse, values[k], now)
		if err != nil {
			return res, err
		}
		for i := range ok {
			if ok[i] {
				taken[rows[k][i]] = true
			}
		}
	}
	res.Taken = len(taken)
	// the page shows the newest as the last one
	s := load(stateFile(dir))
	if newest != nil && (s.Last == nil || newest.At > s.Last.At) {
		s.Last = newest
		if at := time.UnixMilli(newest.At); at.After(s.Tried) {
			s.Tried = at
		}
		return res, s.write(stateFile(dir))
	}
	return res, nil
}
