package main

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	base62Chars    = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	shortCodeLen   = 6
	maxBatchSize   = 100
	defaultRedirect = 302
)

type ShortLink struct {
	OriginalURL string    `json:"original_url"`
	ShortCode   string    `json:"short_code"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at,omitempty"`
	Custom      bool      `json:"custom"`
}

type VisitRecord struct {
	Timestamp time.Time `json:"timestamp"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"user_agent"`
	Referer   string    `json:"referer"`
}

type StatsResponse struct {
	TotalVisits     int            `json:"total_visits"`
	Last24hVisits   int            `json:"last_24h_visits"`
	RefererStats    map[string]int `json:"referer_stats"`
}

type ShortenRequest struct {
	URL         string `json:"url"`
	CustomCode  string `json:"custom_code,omitempty"`
	ExpiresAt   int64  `json:"expires_at,omitempty"`
}

type ShortenResponse struct {
	ShortCode   string `json:"short_code"`
	ShortURL    string `json:"short_url"`
	OriginalURL string `json:"original_url"`
}

type BatchShortenRequest struct {
	Items []ShortenRequest `json:"items"`
}

type BatchShortenResponse struct {
	Success []ShortenResponse `json:"success"`
	Failed  []FailedItem      `json:"failed"`
}

type FailedItem struct {
	URL   string `json:"url"`
	Error string `json:"error"`
}

type Config struct {
	Port     int
	Domain   string
	Redirect int
}

var (
	links      = make(map[string]*ShortLink)
	visits     = make(map[string][]VisitRecord)
	linksMutex sync.RWMutex
	visitsMutex sync.RWMutex
	config     Config
	codeRegex  = regexp.MustCompile(`^[a-zA-Z0-9]+$`)
)

func main() {
	flag.IntVar(&config.Port, "port", 8080, "Server port")
	flag.StringVar(&config.Domain, "domain", "http://sho.rt", "Short domain")
	flag.IntVar(&config.Redirect, "redirect", defaultRedirect, "Redirect status code (301 or 302)")
	flag.Parse()

	if config.Redirect != 301 && config.Redirect != 302 {
		config.Redirect = defaultRedirect
	}

	config.Domain = strings.TrimRight(config.Domain, "/")

	mux := http.NewServeMux()

	mux.HandleFunc("/shorten", handleShorten)
	mux.HandleFunc("/shorten/batch", handleBatchShorten)
	mux.HandleFunc("/stats/", handleStats)
	mux.HandleFunc("/qr/", handleQR)
	mux.HandleFunc("/", handleRedirect)

	addr := fmt.Sprintf(":%d", config.Port)
	fmt.Printf("Short URL server running on %s, domain: %s\n", addr, config.Domain)
	http.ListenAndServe(addr, mux)
}

func generateShortCode() string {
	result := make([]byte, shortCodeLen)
	for i := range result {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(base62Chars))))
		result[i] = base62Chars[n.Int64()]
	}
	return string(result)
}

func generateUniqueShortCode() (string, error) {
	maxRetries := 5
	for i := 0; i < maxRetries; i++ {
		code := generateShortCode()
		linksMutex.RLock()
		_, exists := links[code]
		linksMutex.RUnlock()
		if !exists {
			return code, nil
		}
	}
	return "", fmt.Errorf("failed to generate unique short code after %d attempts", maxRetries)
}

func isValidCustomCode(code string) bool {
	if len(code) < 1 || len(code) > 32 {
		return false
	}
	return codeRegex.MatchString(code)
}

func isValidURL(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

func getClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		ips := strings.Split(xff, ",")
		if len(ips) > 0 {
			return strings.TrimSpace(ips[0])
		}
	}
	parts := strings.Split(r.RemoteAddr, ":")
	return parts[0]
}

func handleShorten(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req ShortenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	resp, err := createShortLink(req)
	if err != nil {
		if strings.Contains(err.Error(), "failed to generate unique short code") {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func createShortLink(req ShortenRequest) (*ShortenResponse, error) {
	if !isValidURL(req.URL) {
		return nil, fmt.Errorf("invalid URL, must start with http:// or https://")
	}

	var shortCode string
	if req.CustomCode != "" {
		if !isValidCustomCode(req.CustomCode) {
			return nil, fmt.Errorf("invalid custom code, only alphanumeric characters allowed (1-32 chars)")
		}
		linksMutex.RLock()
		_, exists := links[req.CustomCode]
		linksMutex.RUnlock()
		if exists {
			return nil, fmt.Errorf("custom code already in use")
		}
		shortCode = req.CustomCode
	} else {
		var err error
		shortCode, err = generateUniqueShortCode()
		if err != nil {
			return nil, err
		}
	}

	var expiresAt time.Time
	if req.ExpiresAt > 0 {
		expiresAt = time.Unix(req.ExpiresAt, 0)
	}

	link := &ShortLink{
		OriginalURL: req.URL,
		ShortCode:   shortCode,
		CreatedAt:   time.Now(),
		ExpiresAt:   expiresAt,
		Custom:      req.CustomCode != "",
	}

	linksMutex.Lock()
	links[shortCode] = link
	linksMutex.Unlock()

	return &ShortenResponse{
		ShortCode:   shortCode,
		ShortURL:    fmt.Sprintf("%s/%s", config.Domain, shortCode),
		OriginalURL: req.URL,
	}, nil
}

func handleBatchShorten(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req BatchShortenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	if len(req.Items) == 0 {
		http.Error(w, "No items provided", http.StatusBadRequest)
		return
	}

	if len(req.Items) > maxBatchSize {
		http.Error(w, fmt.Sprintf("Maximum %d items allowed per batch", maxBatchSize), http.StatusBadRequest)
		return
	}

	var success []ShortenResponse
	var failed []FailedItem

	for _, item := range req.Items {
		resp, err := createShortLink(item)
		if err != nil {
			failed = append(failed, FailedItem{
				URL:   item.URL,
				Error: err.Error(),
			})
		} else {
			success = append(success, *resp)
		}
	}

	response := BatchShortenResponse{
		Success: success,
		Failed:  failed,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func handleRedirect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	code := strings.TrimPrefix(r.URL.Path, "/")
	if code == "" {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Short URL Service"))
		return
	}

	linksMutex.RLock()
	link, exists := links[code]
	linksMutex.RUnlock()

	if !exists {
		http.Error(w, "Short code not found", http.StatusNotFound)
		return
	}

	if !link.ExpiresAt.IsZero() && time.Now().After(link.ExpiresAt) {
		http.Error(w, "Short link has expired", http.StatusGone)
		return
	}

	recordVisit(code, r)
	http.Redirect(w, r, link.OriginalURL, config.Redirect)
}

func recordVisit(code string, r *http.Request) {
	visit := VisitRecord{
		Timestamp: time.Now(),
		IP:        getClientIP(r),
		UserAgent: r.UserAgent(),
		Referer:   r.Referer(),
	}

	visitsMutex.Lock()
	visits[code] = append(visits[code], visit)
	visitsMutex.Unlock()
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	code := strings.TrimPrefix(r.URL.Path, "/stats/")
	if code == "" {
		http.Error(w, "Short code required", http.StatusBadRequest)
		return
	}

	linksMutex.RLock()
	_, exists := links[code]
	linksMutex.RUnlock()

	if !exists {
		http.Error(w, "Short code not found", http.StatusNotFound)
		return
	}

	visitsMutex.RLock()
	records := visits[code]
	visitsMutex.RUnlock()

	totalVisits := len(records)
	last24h := time.Now().Add(-24 * time.Hour)
	last24hVisits := 0
	refererStats := make(map[string]int)

	for _, visit := range records {
		if visit.Timestamp.After(last24h) {
			last24hVisits++
		}
		referer := visit.Referer
		if referer == "" {
			referer = "direct"
		}
		refererStats[referer]++
	}

	response := StatsResponse{
		TotalVisits:   totalVisits,
		Last24hVisits: last24hVisits,
		RefererStats:  refererStats,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func handleQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	code := strings.TrimPrefix(r.URL.Path, "/qr/")
	if code == "" {
		http.Error(w, "Short code required", http.StatusBadRequest)
		return
	}

	linksMutex.RLock()
	_, exists := links[code]
	linksMutex.RUnlock()

	if !exists {
		http.Error(w, "Short code not found", http.StatusNotFound)
		return
	}

	shortURL := fmt.Sprintf("%s/%s", config.Domain, code)
	svg := generateQRCodeSVG(shortURL)

	w.Header().Set("Content-Type", "image/svg+xml")
	w.Write([]byte(svg))
}

type qrVersion struct {
	version        int
	totalCodewords int
	ecCodewords    int
	dataCodewords  int
	ecBlocks       []ecBlock
}

type ecBlock struct {
	numBlocks int
	dataLen   int
}

var qrVersions = []qrVersion{
	{1, 26, 7, 19, []ecBlock{{1, 19}}},
	{2, 44, 10, 34, []ecBlock{{1, 34}}},
	{3, 70, 15, 55, []ecBlock{{1, 55}}},
	{4, 100, 20, 80, []ecBlock{{1, 80}}},
	{5, 134, 26, 108, []ecBlock{{1, 108}}},
	{6, 172, 36, 136, []ecBlock{{2, 68}}},
	{7, 196, 40, 156, []ecBlock{{2, 78}}},
	{8, 242, 48, 194, []ecBlock{{2, 97}}},
	{9, 292, 60, 232, []ecBlock{{2, 116}}},
	{10, 346, 72, 274, []ecBlock{{2, 68}, {2, 69}}},
}

func parseECBlock(args ...int) []ecBlock {
	var blocks []ecBlock
	for i := 0; i < len(args); i += 2 {
		blocks = append(blocks, ecBlock{numBlocks: args[i], dataLen: args[i+1]})
	}
	return blocks
}

func generateQRCodeSVG(content string) string {
	matrix, size := generateQRMatrix(content)
	cellSize := 8
	quietZone := 4 * cellSize
	totalSize := size*cellSize + 2*quietZone

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d">`, totalSize, totalSize, totalSize, totalSize))
	sb.WriteString(`<rect width="100%" height="100%" fill="white"/>`)

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if matrix[y][x] {
				px := quietZone + x*cellSize
				py := quietZone + y*cellSize
				sb.WriteString(fmt.Sprintf(`<rect x="%d" y="%d" width="%d" height="%d" fill="black"/>`, px, py, cellSize, cellSize))
			}
		}
	}

	sb.WriteString(`</svg>`)
	return sb.String()
}

func generateQRMatrix(content string) ([][]bool, int) {
	version := selectVersion(content)
	size := 17 + 4*version

	matrix := make([][]bool, size)
	for i := range matrix {
		matrix[i] = make([]bool, size)
	}

	placeFinderPatterns(matrix, size)
	placeTimingPatterns(matrix, size)
	placeAlignmentPatterns(matrix, version, size)
	reserveFormatInfo(matrix, size)

	dataBits := encodeData(content, version)
	placeData(matrix, size, dataBits)

	applyMask(matrix, size)
	placeFormatInfo(matrix, size)

	return matrix, size
}

func selectVersion(content string) int {
	alphanumericLen := len(content)
	for _, v := range qrVersions {
		capacity := (v.dataCodewords * 8) / 11
		if alphanumericLen <= capacity {
			return v.version
		}
	}
	return 10
}

func encodeData(content string, version int) []bool {
	alphaMap := make(map[rune]int)
	for i, c := range "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ $%*+-./:" {
		alphaMap[c] = i
	}

	var bits []bool

	modeIndicator := []bool{false, false, true, false}
	bits = append(bits, modeIndicator...)

	lengthBits := 9
	if version >= 10 {
		lengthBits = 11
	}
	lengthVal := len(content)
	for i := lengthBits - 1; i >= 0; i-- {
		bits = append(bits, (lengthVal>>i)&1 == 1)
	}

	upperContent := strings.ToUpper(content)
	for i := 0; i < len(upperContent); i += 2 {
		if i+1 < len(upperContent) {
			c1 := alphaMap[rune(upperContent[i])]
			c2 := alphaMap[rune(upperContent[i+1])]
			val := c1*45 + c2
			for j := 10; j >= 0; j-- {
				bits = append(bits, (val>>j)&1 == 1)
			}
		} else {
			val := alphaMap[rune(upperContent[i])]
			for j := 5; j >= 0; j-- {
				bits = append(bits, (val>>j)&1 == 1)
			}
		}
	}

	v := qrVersions[version-1]
	totalDataBits := v.dataCodewords * 8

	if len(bits)+4 <= totalDataBits {
		bits = append(bits, false, false, false, false)
	}

	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}

	codewords := make([]int, len(bits)/8)
	for i := range codewords {
		for j := 0; j < 8; j++ {
			if bits[i*8+j] {
				codewords[i] |= 1 << (7 - j)
			}
		}
	}

	padding := []int{0xEC, 0x11}
	pi := 0
	for len(codewords) < v.dataCodewords {
		codewords = append(codewords, padding[pi%2])
		pi++
	}

	ecCodewords := generateECCodewords(codewords, v.ecCodewords)
	finalCodewords := interleave(codewords, ecCodewords, v.ecBlocks)

	finalBits := make([]bool, 0, len(finalCodewords)*8)
	for _, cw := range finalCodewords {
		for j := 7; j >= 0; j-- {
			finalBits = append(finalBits, (cw>>j)&1 == 1)
		}
	}

	return finalBits
}

func generateECCodewords(data []int, ecLen int) []int {
	genPoly := []int{1}
	for i := 0; i < ecLen; i++ {
		genPoly = gfPolyMultiply(genPoly, []int{1, gfExp[i]})
	}

	msgPoly := make([]int, len(data)+ecLen)
	copy(msgPoly, data)

	for i := 0; i < len(data); i++ {
		coeff := msgPoly[i]
		if coeff != 0 {
			for j := 0; j < len(genPoly); j++ {
				msgPoly[i+j] = gfAdd(msgPoly[i+j], gfMultiply(coeff, genPoly[j]))
			}
		}
	}

	return msgPoly[len(data):]
}

func interleave(data []int, ec []int, ecBlocks []ecBlock) []int {
	var dataBlocks [][]int
	var ecBlocksResult [][]int
	offset := 0

	for _, block := range ecBlocks {
		for b := 0; b < block.numBlocks; b++ {
			dataBlocks = append(dataBlocks, data[offset:offset+block.dataLen])
			offset += block.dataLen
		}
	}

	ecPerBlock := len(ec) / len(dataBlocks)
	for i := range dataBlocks {
		ecBlocksResult = append(ecBlocksResult, ec[i*ecPerBlock:(i+1)*ecPerBlock])
	}

	maxDataLen := 0
	for _, db := range dataBlocks {
		if len(db) > maxDataLen {
			maxDataLen = len(db)
		}
	}

	var result []int
	for i := 0; i < maxDataLen; i++ {
		for _, db := range dataBlocks {
			if i < len(db) {
				result = append(result, db[i])
			}
		}
	}

	for i := 0; i < ecPerBlock; i++ {
		for _, eb := range ecBlocksResult {
			result = append(result, eb[i])
		}
	}

	return result
}

var gfExp = make([]int, 512)
var gfLog = make([]int, 256)

func init() {
	qrVersions[9].ecBlocks = parseECBlock(2, 68, 2, 69)

	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = x
		gfLog[x] = i
		x = gfMultiply(x, 2)
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfAdd(a, b int) int {
	return a ^ b
}

func gfMultiply(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[gfLog[a]+gfLog[b]]
}

func gfPolyMultiply(a, b []int) []int {
	result := make([]int, len(a)+len(b)-1)
	for i := range a {
		for j := range b {
			result[i+j] = gfAdd(result[i+j], gfMultiply(a[i], b[j]))
		}
	}
	return result
}

func placeFinderPatterns(matrix [][]bool, size int) {
	positions := []struct{ x, y int }{{0, 0}, {size - 7, 0}, {0, size - 7}}
	for _, pos := range positions {
		for dy := 0; dy < 7; dy++ {
			for dx := 0; dx < 7; dx++ {
				px := pos.x + dx
				py := pos.y + dy
				isOuter := dx == 0 || dx == 6 || dy == 0 || dy == 6
				isInner := dx >= 2 && dx <= 4 && dy >= 2 && dy <= 4
				matrix[py][px] = isOuter || isInner
			}
		}
	}
}

func placeTimingPatterns(matrix [][]bool, size int) {
	for i := 8; i < size-8; i++ {
		matrix[6][i] = i%2 == 0
		matrix[i][6] = i%2 == 0
	}
}

func placeAlignmentPatterns(matrix [][]bool, version, size int) {
	if version == 1 {
		return
	}

	positions := getAlignmentPatternPositions(version)
	for _, x := range positions {
		for _, y := range positions {
			if (x == 6 && y == 6) || (x == 6 && y == size-7) || (x == size-7 && y == 6) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					isOuter := dx == -2 || dx == 2 || dy == -2 || dy == 2
					isCenter := dx == 0 && dy == 0
					matrix[y+dy][x+dx] = isOuter || isCenter
				}
			}
		}
	}
}

func getAlignmentPatternPositions(version int) []int {
	posMap := map[int][]int{
		2: {6, 18},
		3: {6, 22},
		4: {6, 26},
		5: {6, 30},
		6: {6, 34},
		7: {6, 22, 38},
		8: {6, 24, 42},
		9: {6, 26, 46},
		10: {6, 28, 50},
	}
	return posMap[version]
}

func reserveFormatInfo(matrix [][]bool, size int) {
	for i := 0; i <= 8; i++ {
		if i != 6 {
			matrix[8][i] = false
		}
		if i != 8 {
			matrix[i][8] = false
		}
	}
	for i := 0; i < 8; i++ {
		matrix[size-1-i][8] = false
		matrix[8][size-1-i] = false
	}
	matrix[size-8][8] = true
}

func placeData(matrix [][]bool, size int, data []bool) {
	bitIdx := 0
	for i := 0; i < (size-1)/2; i++ {
		col := size - 1 - 2*i
		if col <= 6 {
			col--
		}
		for j := 0; j < size; j++ {
			y := j
			if i%2 == 1 {
				y = size - 1 - j
			}
			for k := 0; k < 2; k++ {
				x := col - k
				if !isReserved(matrix, x, y, size) {
					if bitIdx < len(data) {
						matrix[y][x] = data[bitIdx]
						bitIdx++
					} else {
						matrix[y][x] = false
					}
				}
			}
		}
	}
}

func isReserved(matrix [][]bool, x, y, size int) bool {
	if (x < 8 && y < 8) || (x > size-8 && y < 8) || (x < 8 && y > size-8) {
		return true
	}
	if x == 6 || y == 6 {
		return true
	}
	if (x >= size-8 && y == 8) || (x == 8 && y >= size-8) {
		return true
	}
	return false
}

func applyMask(matrix [][]bool, size int) {
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if isReserved(matrix, x, y, size) {
				continue
			}
			if (x+y)%2 == 0 {
				matrix[y][x] = !matrix[y][x]
			}
		}
	}
}

func placeFormatInfo(matrix [][]bool, size int) {
	formatBits := calculateFormatBits(0, 0)

	for i := 0; i <= 5; i++ {
		matrix[8][i] = formatBits[i]
	}
	matrix[8][7] = formatBits[6]
	matrix[8][8] = formatBits[7]
	matrix[7][8] = formatBits[8]
	for i := 9; i < 15; i++ {
		matrix[14-i][8] = formatBits[i]
	}

	for i := 0; i < 8; i++ {
		matrix[size-1-i][8] = formatBits[i]
	}
	for i := 8; i < 15; i++ {
		matrix[8][size-15+i] = formatBits[i]
	}
	matrix[size-8][8] = true
}

func calculateFormatBits(ecLevel, mask int) []bool {
	data := (ecLevel << 3) | mask
	formatPoly := []int{1, 0, 1, 0, 0, 1, 1, 0, 1, 1, 1}

	rem := data
	for i := 4; i >= 0; i-- {
		if (rem>>i)&1 == 1 {
			for j := range formatPoly {
				if i+j < 5 {
					rem ^= formatPoly[j] << (i + j)
				}
			}
		}
	}

	bits := make([]bool, 15)
	for i := 0; i < 5; i++ {
		bits[i] = (data>>(4-i))&1 == 1
	}
	for i := 0; i < 10; i++ {
		bits[i+5] = (rem>>(9-i))&1 == 1
	}

	for i := range bits {
		bits[i] = !bits[i]
	}

	return bits
}
