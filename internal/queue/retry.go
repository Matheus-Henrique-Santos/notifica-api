package queue

import (
	"time"

	"github.com/riverqueue/river/rivertype"
)

// quadraticRetry espera base × tentativa² entre as tentativas.
type quadraticRetry struct{ base time.Duration }

func (p quadraticRetry) NextRetry(job *rivertype.JobRow) time.Time {
	n := time.Duration(job.Attempt)
	return time.Now().Add(p.base * n * n)
}
