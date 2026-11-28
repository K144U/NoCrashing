// Package dataset generates deterministic synthetic candidates, exam-city seat
// quotas, ranked city preferences (uniform or Zipf-skewed), and verifiable
// binary document payloads for RegBench. No real candidate data are used.
package dataset

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand/v2"
)

// Config controls a synthetic registration dataset.
type Config struct {
	Seed       uint64  `json:"seed" yaml:"seed"`
	Candidates int     `json:"candidates" yaml:"candidates"`
	NumCities  int     `json:"num_cities" yaml:"num_cities"`
	TotalSeats int     `json:"total_seats" yaml:"total_seats"`
	ZipfAlpha  float64 `json:"zipf_alpha" yaml:"zipf_alpha"` // 0 = uniform; >0 = Zipf skew (e.g. 0.8, 1.4)
	DocBytes   int     `json:"doc_bytes" yaml:"doc_bytes"`   // combined photo+signature size (e.g. 150 KB, NIFTEE/GATE range)
}

// DefaultConfig returns sensible defaults matching NIFTEE 2027 / GATE 2026 ranges.
func DefaultConfig() Config {
	return Config{
		Seed:       20261121,
		Candidates: 50000,
		NumCities:  50,
		TotalSeats: 55000,
		ZipfAlpha:  0.8,
		DocBytes:   150 * 1024, // 150 KB (within NIFTEE 10-200 KB photo + 10-50 KB signature)
	}
}

// City describes one examination centre city and its seat capacity.
type City struct {
	ID       int    `json:"city_id"`
	Name     string `json:"city_name"`
	Capacity int    `json:"capacity"`
}

// Candidate is one synthetic exam applicant.
type Candidate struct {
	ID        int64  `json:"candidate_id"`
	Name      string `json:"name"`
	Category  string `json:"category"`
	Choice1   int    `json:"choice1"`
	Choice2   int    `json:"choice2"`
	Choice3   int    `json:"choice3"`
	DocBytes  int    `json:"doc_bytes"`
	DocSHA256 string `json:"doc_sha256"`
}

var (
	cityNames = []string{
		"Lucknow", "Prayagraj", "Kanpur", "Varanasi", "Agra",
		"Meerut", "Ghaziabad", "Noida", "Gorakhpur", "Bareilly",
		"Aligarh", "Moradabad", "Saharanpur", "Jhansi", "Mathura",
		"Ayodhya", "Firozabad", "Muzaffarnagar", "Shahjahanpur", "Rampur",
		"Etawah", "Mirzapur", "Bulandshahr", "Budaun", "Farrukhabad",
		"Hapur", "Sitapur", "Lakhimpur", "Banda", "Sultanpur",
		"Jaunpur", "Azamgarh", "Ballia", "Deoria", "Basti",
		"Gonda", "Bahraich", "Hardoi", "Unnao", "RaeBareli",
		"Pratapgarh", "Fatehpur", "Orai", "Lalitpur", "Mahoba",
		"Chitrakoot", "Mainpuri", "Etah", "Kasganj", "Hathras",
	}
	firstNames = []string{
		"Aarav", "Vivaan", "Aditya", "Vihaan", "Arjun", "Sai", "Reyansh", "Ayaan",
		"Krishna", "Ishaan", "Ananya", "Diya", "Saanvi", "Aadhya", "Pari", "Myra",
		"Ira", "Riya", "Kavya", "Prachi", "Rohan", "Siddharth", "Neha", "Pooja",
	}
	lastNames = []string{
		"Sharma", "Verma", "Gupta", "Singh", "Kumar", "Mishra", "Tripathi", "Tiwari",
		"Yadav", "Pandey", "Patel", "Srivastava", "Chauhan", "Dubey", "Shukla", "Joshi",
	}
	categories = []string{"GEN", "OBC-NCL", "SC", "ST", "EWS"}
)

// Cities generates the list of exam cities with equal seat capacities summing to
// at least cfg.TotalSeats (so preference skew, not artificial capacity shortage,
// drives hotspot contention on top-ranked cities).
func Cities(cfg Config) []City {
	if cfg.NumCities <= 0 {
		cfg.NumCities = 50
	}
	if cfg.TotalSeats <= 0 {
		cfg.TotalSeats = cfg.Candidates
	}
	base := cfg.TotalSeats / cfg.NumCities
	rem := cfg.TotalSeats % cfg.NumCities
	out := make([]City, cfg.NumCities)
	for i := 0; i < cfg.NumCities; i++ {
		cap := base
		if i < rem {
			cap++
		}
		name := fmt.Sprintf("City-%02d", i+1)
		if i < len(cityNames) {
			name = cityNames[i]
		}
		out[i] = City{ID: i + 1, Name: name, Capacity: cap}
	}
	return out
}

// CityWeights computes sampling probabilities over 1..numCities for Zipf skew alpha.
// When alpha <= 0, all cities have equal weight.
func CityWeights(numCities int, alpha float64) []float64 {
	if numCities <= 0 {
		numCities = 50
	}
	cdf := make([]float64, numCities)
	var sum float64
	for i := 0; i < numCities; i++ {
		w := 1.0
		if alpha > 0 {
			w = 1.0 / math.Pow(float64(i+1), alpha)
		}
		sum += w
		cdf[i] = sum
	}
	for i := range cdf {
		cdf[i] /= sum
	}
	return cdf
}

func sampleDistinct3(rng *rand.Rand, cdf []float64) (int, int, int) {
	n := len(cdf)
	pick := func() int {
		u := rng.Float64()
		lo, hi := 0, n-1
		for lo < hi {
			mid := (lo + hi) / 2
			if u <= cdf[mid] {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		return lo + 1
	}
	c1 := pick()
	c2 := pick()
	for c2 == c1 && n > 1 {
		c2 = (c1 % n) + 1
		if rng.Float64() < 0.7 {
			c2 = pick()
		}
	}
	c3 := pick()
	for (c3 == c1 || c3 == c2) && n > 2 {
		c3 = (c3 % n) + 1
		if c3 != c1 && c3 != c2 {
			break
		}
		c3 = ((c3) % n) + 1
	}
	return c1, c2, c3
}

// CandidateAt deterministically generates the candidate with ID (1-based) so
// any process (portal, load generator, oracle) can reconstruct the ground truth
// without storing all candidates in memory.
func CandidateAt(cfg Config, id int64, cdf []float64) Candidate {
	if cfg.NumCities <= 0 {
		cfg.NumCities = 50
	}
	if cfg.DocBytes <= 0 {
		cfg.DocBytes = 150 * 1024
	}
	if cdf == nil {
		cdf = CityWeights(cfg.NumCities, cfg.ZipfAlpha)
	}
	rng := rand.New(rand.NewPCG(cfg.Seed, uint64(id)*0x9e3779b97f4a7c15))
	fn := firstNames[rng.IntN(len(firstNames))]
	ln := lastNames[rng.IntN(len(lastNames))]
	cat := categories[rng.IntN(len(categories))]
	c1, c2, c3 := sampleDistinct3(rng, cdf)
	return Candidate{
		ID:        id,
		Name:      fn + " " + ln,
		Category:  cat,
		Choice1:   c1,
		Choice2:   c2,
		Choice3:   c3,
		DocBytes:  cfg.DocBytes,
		DocSHA256: ExpectedDocSHA256(cfg.Seed, id, cfg.DocBytes),
	}
}

// BuildDocPayload generates the deterministic binary document payload (e.g.
// photograph + signature blob) for candidateID of length size bytes.
// To stay fast while producing unique, verifiable content per candidate, it
// writes a 64-byte candidate header into a reusable pattern buffer.
func BuildDocPayload(seed uint64, candidateID int64, size int) []byte {
	if size < 64 {
		size = 64
	}
	buf := make([]byte, size)
	// Fill with a deterministic 64-byte repeating block derived from seed, plus
	// candidate-specific header in the first 32 bytes and trailer in the last 32.
	var hdr [32]byte
	binary.LittleEndian.PutUint64(hdr[0:8], seed)
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(candidateID))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(size))
	binary.LittleEndian.PutUint64(hdr[24:32], seed^uint64(candidateID)*0x517cc1b727220a95)
	copy(buf[:32], hdr[:])
	// Deterministic body fill (fast).
	for i := 32; i < size-32; i += 32 {
		copy(buf[i:], hdr[:])
	}
	copy(buf[size-32:], hdr[:])
	return buf
}

// ExpectedDocSHA256 returns the hex-encoded SHA-256 of BuildDocPayload(seed, candidateID, size).
func ExpectedDocSHA256(seed uint64, candidateID int64, size int) string {
	sum := sha256.Sum256(BuildDocPayload(seed, candidateID, size))
	return hex.EncodeToString(sum[:])
}

// SignUploadReceipt produces an HMAC-SHA256 token over (candidateID, sha256Hex, size)
// used by the presigned object storage service (W1-W5) to prove to the portal that
// the candidate's document was uploaded and verified directly at object storage.
func SignUploadReceipt(secret string, candidateID int64, sha256Hex string, size int) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d:%s:%d", candidateID, sha256Hex, size)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyUploadReceipt checks an upload receipt token in constant time.
func VerifyUploadReceipt(secret string, candidateID int64, sha256Hex string, size int, sig string) bool {
	expected := SignUploadReceipt(secret, candidateID, sha256Hex, size)
	return hmac.Equal([]byte(expected), []byte(sig))
}
