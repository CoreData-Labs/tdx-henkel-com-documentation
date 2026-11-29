// Package main implements a command line application that queries the Henkel
// technical datasheet GraphQL API and downloads every PDF datasheet it finds.
package main // declare the executable package

import ( // begin the import block
	"bytes"         // used to build the request body and to search for PDF markers
	"context"       // used for cancellation and graceful shutdown
	"crypto/sha256" // used to build deterministic filename suffixes
	"encoding/hex"  // used to turn hash bytes into lowercase hexadecimal text
	"encoding/json" // used to encode the request and decode the response
	"errors"        // used to create and compare errors
	"fmt"           // used for formatted error messages
	"io"            // used for streaming copy operations
	"log"           // used for timestamped console logging
	"net/http"      // used for HTTP requests
	"net/url"       // used for URL parsing
	"os"            // used for files, directories and process exit
	"os/signal"     // used to react to interrupt signals
	"path"          // used to extract the last element of a URL path
	"path/filepath" // used to build operating system file paths
	"sort"          // used to keep output ordering deterministic
	"strings"       // used for string manipulation
	"sync"          // used for the worker group
	"sync/atomic"   // used for thread safe counters
	"syscall"       // used for the termination signal constant
	"time"          // used for timeouts and backoff delays
) // end the import block

const ( // begin the constant block
	henkelSearchAPIEndpointURL    = "https://s-weu-prd-raqnsp-apim.azure-api.net/raqnwebTdsSearch/raqnwebTdsSearch"                                  // API endpoint
	henkelUserAgentHeaderValue    = "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36" // browser-like user agent
	henkelSubscriptionKeyValue    = "d0ef4b864c154cd3a8d4d042d2988329"                                                                               // hardcoded API subscription key (never written to the logs)
	defaultOutputDirectoryName    = "PDFs"                                                                                                           // default output folder name
	defaultMaximumRetries         = 3                                                                                                                // default number of retries after the first attempt
	defaultConcurrentDownloads    = 5                                                                                                                // default number of parallel downloads
	defaultDownloadTimeoutSeconds = 120                                                                                                              // default total time allowed for one download attempt
	defaultAPITimeoutSeconds      = 120                                                                                                              // default total time allowed for one API request
	searchPageSize                = 10000                                                                                                            // number of products requested per API page (preserved from the original request)
	maximumPaginationPages        = 100                                                                                                              // safety limit so pagination can never loop forever
	pdfFileExtension              = ".pdf"                                                                                                           // extension of every downloaded file
	pdfMagicHeaderText            = "%PDF-"                                                                                                          // bytes every PDF file starts with
	pdfEndMarkerText              = "%%EOF"                                                                                                          // marker normally found near the end of a PDF
	pdfEndMarkerSearchWindowBytes = 2048                                                                                                             // how many trailing bytes are searched for the end marker
	uniqueSuffixHashLength        = 8                                                                                                                // initial length of the collision suffix
	fallbackFileNameStem          = "document"                                                                                                       // stem used when sanitizing leaves nothing
) // end the constant block

// The GraphQL query text is preserved exactly from the original snippet.
const raqnwebTdsSearchGraphQLQuery = `query RaqnwebTdsSearch(
      $term: String
      $size: Int
      $offset: Int
      $countries: [String!]
      $countryLogic: RaqnwebFilterBehaviour
      $language: String!
      $filterFields: [TdsFilterOption!]
 $filters: [TdsFilter!]
    ) {
    raqnwebTdsSearch(
      term: $term
      size: $size
      offset: $offset
      countries: $countries
      countryLogic: $countryLogic
      language: $language
      filterFields: $filterFields
 filters: $filters
    ) {
      resultCount
      results {
        productTitle, technology, cure, application,
        brand, sbu,
        documents { country, language, url}
      },
      
      filterableOptions {
        name, options { name, count }
      }
    
    }
  }
  `

// applicationConfiguration holds every runtime setting of the application.
type applicationConfiguration struct { // begin struct
	subscriptionKey     string        // secret API key (never logged)
	maximumRetries      int           // retries after the first failed attempt
	concurrentDownloads int           // number of parallel download workers
	downloadTimeout     time.Duration // total time allowed per download attempt
	apiTimeout          time.Duration // total time allowed per API request
	outputDirectoryPath string        // folder receiving the PDFs
} // end struct

// debugLogger writes every message with a timestamp and a level label.
type debugLogger struct { // begin struct
	underlyingLogger *log.Logger // standard library logger that adds timestamps
} // end struct

// newDebugLogger creates a logger that writes to standard output.
func newDebugLogger() *debugLogger { // begin function
	return &debugLogger{underlyingLogger: log.New(os.Stdout, "", log.Ldate|log.Ltime|log.Lmicroseconds)} // timestamped logger
} // end function

// logDebug writes one DEBUG level message.
func (loggerInstance *debugLogger) logDebug(messageFormat string, messageArguments ...any) { // begin function
	loggerInstance.underlyingLogger.Printf("[DEBUG] "+messageFormat, messageArguments...) // prefix the level and print
} // end function

// graphQLSiteVariables mirrors the "site" request variable.
type graphQLSiteVariables struct { // begin struct
	Tenant   string `json:"tenant"`   // tenant name
	Country  string `json:"country"`  // site country
	Language string `json:"language"` // site language
} // end struct

// graphQLFilterFieldVariable mirrors one entry of "filterFields".
type graphQLFilterFieldVariable struct { // begin struct
	Name string `json:"name"`           // field name
	Sort string `json:"sort"`           // sort order
	Type string `json:"type,omitempty"` // optional field type
} // end struct

// graphQLFilterVariable mirrors one entry of "filters".
type graphQLFilterVariable struct { // begin struct
	Name             string   `json:"name"`             // filter name
	Values           []string `json:"values"`           // accepted values
	Type             string   `json:"type"`             // filter type
	FilterCondition  string   `json:"filterCondition"`  // AND or OR
	KeepFilterValues bool     `json:"keepFilterValues"` // keep values flag
} // end struct

// graphQLSearchVariables mirrors the complete "variables" object.
type graphQLSearchVariables struct { // begin struct
	Site               graphQLSiteVariables         `json:"site"`               // site block
	Size               int                          `json:"size"`               // page size
	Offset             int                          `json:"offset"`             // page offset
	Term               *string                      `json:"term"`               // null search term (nil encodes as null)
	FilterFields       []graphQLFilterFieldVariable `json:"filterFields"`       // facet fields
	Filters            []graphQLFilterVariable      `json:"filters"`            // active filters
	NestedFilterFields []any                        `json:"nestedFilterFields"` // empty list
	NestedFilters      []any                        `json:"nestedFilters"`      // empty list
	RangeFilterFields  []any                        `json:"rangeFilterFields"`  // empty list
	RangeFilters       []any                        `json:"rangeFilters"`       // empty list
	Sort               string                       `json:"sort"`               // result sorting
	Language           string                       `json:"language"`           // query language
	Countries          []string                     `json:"countries"`          // country list
	CountryLogic       string                       `json:"countryLogic"`       // whitelist or blacklist behaviour
} // end struct

// graphQLSearchRequestBody is the complete JSON body sent to the API.
type graphQLSearchRequestBody struct { // begin struct
	Query     string                 `json:"query"`     // GraphQL query text
	Variables graphQLSearchVariables `json:"variables"` // query variables
} // end struct

// henkelDocumentRecord is one document entry of a product.
type henkelDocumentRecord struct { // begin struct
	Country  string `json:"country"`  // document country
	Language string `json:"language"` // document language
	URL      string `json:"url"`      // document URL
} // end struct

// henkelProductRecord is one product entry of the response.
type henkelProductRecord struct { // begin struct
	ProductTitle          string                 `json:"productTitle"` // product title
	Technology            string                 `json:"technology"`   // technology
	Cure                  string                 `json:"cure"`         // cure type
	Application           string                 `json:"application"`  // application
	Brand                 string                 `json:"brand"`        // brand
	StrategicBusinessUnit string                 `json:"sbu"`          // business unit
	Documents             []henkelDocumentRecord `json:"documents"`    // attached documents
} // end struct

// graphQLErrorRecord is one error reported by the GraphQL server.
type graphQLErrorRecord struct { // begin struct
	Message string `json:"message"` // error text
} // end struct

// graphQLSearchResponseBody is the decoded API response.
type graphQLSearchResponseBody struct { // begin struct
	Data struct { // begin data block
		SearchResult struct { // begin search result block
			ResultCount int                   `json:"resultCount"` // total number of matching products
			Results     []henkelProductRecord `json:"results"`     // products of this page
		} `json:"raqnwebTdsSearch"` // end search result block
	} `json:"data"` // end data block
	Errors []graphQLErrorRecord `json:"errors"` // optional GraphQL errors
} // end struct

// pdfDownloadTask pairs one source URL with its final local filename.
type pdfDownloadTask struct { // begin struct
	SourceURL       string // where the PDF comes from
	SafeFileName    string // sanitized filename
	DestinationPath string // full local path
} // end struct

// downloadStatistics counts download outcomes using atomic counters.
type downloadStatistics struct { // begin struct
	downloadedCount int64 // successfully downloaded PDFs
	skippedCount    int64 // PDFs skipped because a valid copy existed
	failedCount     int64 // PDFs that failed after all retries
	cancelledCount  int64 // PDFs never attempted because of shutdown
} // end struct

// main only delegates to runApplication so deferred calls always run.
func main() { // begin function
	os.Exit(runApplication()) // exit with the code returned by the application
} // end function

// runApplication runs the full workflow and returns the process exit code.
func runApplication() int { // begin function
	applicationLogger := newDebugLogger()                         // create the logger
	applicationLogger.logDebug("application starting")            // log startup
	defer applicationLogger.logDebug("application shutting down") // log shutdown when the function returns

	applicationContext, cancelApplicationContext := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // cancel on Ctrl+C or SIGTERM
	defer cancelApplicationContext()                                                                                          // release signal resources

	configuration, configurationError := loadApplicationConfiguration(applicationLogger) // read settings
	if configurationError != nil {                                                       // check for failure
		applicationLogger.logDebug("ERROR: invalid configuration: %v", configurationError) // report it
		return 1                                                                           // fail
	} // end if

	if directoryError := createPDFDownloadDirectory(applicationLogger, configuration.outputDirectoryPath); directoryError != nil { // create folder
		applicationLogger.logDebug("ERROR: cannot create download directory: %v", directoryError) // report it
		return 1                                                                                  // fail
	} // end if

	apiHTTPClient := &http.Client{Timeout: configuration.apiTimeout}                                                  // client used for API calls
	allProducts, searchError := fetchAllProducts(applicationContext, applicationLogger, apiHTTPClient, configuration) // query the API
	if searchError != nil {                                                                                           // check for failure
		applicationLogger.logDebug("ERROR: API search failed: %v", searchError) // report it
		return 1                                                                // fail
	} // end if

	totalDocumentCount, allPDFURLs := extractAllPDFDocumentURLs(applicationLogger, allProducts)                                                  // collect PDF URLs
	uniquePDFURLs := removeDuplicatePDFURLs(applicationLogger, allPDFURLs)                                                                       // remove duplicates
	applicationLogger.logDebug("discovered products=%d documents=%d uniquePDFURLs=%d", len(allProducts), totalDocumentCount, len(uniquePDFURLs)) // log totals

	downloadTasks := buildDownloadTasks(applicationLogger, uniquePDFURLs, configuration.outputDirectoryPath)                                       // build unique filenames
	statistics := downloadAllPDFDocuments(applicationContext, applicationLogger, configuration, downloadTasks)                                     // download everything
	logDownloadSummary(applicationLogger, len(allProducts), totalDocumentCount, len(uniquePDFURLs), statistics, configuration.outputDirectoryPath) // print summary

	if applicationContext.Err() != nil { // shutdown was requested
		return 130 // conventional interrupted exit code
	} // end if
	return 0 // success (individual download failures are reported in the summary)
} // end function

// loadApplicationConfiguration builds the configuration from the built-in constants (no user arguments).
func loadApplicationConfiguration(applicationLogger *debugLogger) (applicationConfiguration, error) { // begin function
	configuration := applicationConfiguration{ // fixed settings
		subscriptionKey:     henkelSubscriptionKeyValue,                                 // hardcoded key
		maximumRetries:      defaultMaximumRetries,                                      // retries after the first attempt
		concurrentDownloads: defaultConcurrentDownloads,                                 // parallel workers
		downloadTimeout:     time.Duration(defaultDownloadTimeoutSeconds) * time.Second, // download timeout
		apiTimeout:          time.Duration(defaultAPITimeoutSeconds) * time.Second,      // API timeout
		outputDirectoryPath: defaultOutputDirectoryName,                                 // output folder
	} // end configuration
	applicationLogger.logDebug("configuration loaded: retries=%d concurrency=%d downloadTimeout=%s apiTimeout=%s outputDirectory=%s subscriptionKeyPresent=true", configuration.maximumRetries, configuration.concurrentDownloads, configuration.downloadTimeout, configuration.apiTimeout, configuration.outputDirectoryPath) // log without the key
	return configuration, nil                                                                                                                                                                                                                                                                                                  // no error possible with fixed settings
} // end function

// createPDFDownloadDirectory creates the output folder when it does not exist.
func createPDFDownloadDirectory(applicationLogger *debugLogger, directoryPath string) error { // begin function
	applicationLogger.logDebug("ensuring download directory exists: %s", directoryPath) // log intent
	if creationError := os.MkdirAll(directoryPath, 0o755); creationError != nil {       // create with parents
		return fmt.Errorf("creating directory %q: %w", directoryPath, creationError) // wrap the error
	} // end if
	applicationLogger.logDebug("download directory is ready: %s", directoryPath) // log success
	return nil                                                                   // no error
} // end function

// buildGraphQLSearchRequestBody builds the request body for one page.
func buildGraphQLSearchRequestBody(pageOffset int) graphQLSearchRequestBody { // begin function
	return graphQLSearchRequestBody{ // return the body
		Query: raqnwebTdsSearchGraphQLQuery, // preserved query text
		Variables: graphQLSearchVariables{ // preserved variables
			Site:   graphQLSiteVariables{Tenant: "adhesive/document-search", Country: "com", Language: "en"}, // site
			Size:   searchPageSize,                                                                           // page size
			Offset: pageOffset,                                                                               // page offset
			Term:   nil,                                                                                      // null term
			FilterFields: []graphQLFilterFieldVariable{ // facet fields
				{Name: "country", Sort: "ALPHABETICALLY", Type: "COUNTRY"},   // country facet
				{Name: "application", Sort: "ALPHABETICALLY"},                // application facet
				{Name: "language", Sort: "ALPHABETICALLY", Type: "LANGUAGE"}, // language facet
				{Name: "technology", Sort: "ALPHABETICALLY"},                 // technology facet
				{Name: "cure", Sort: "ALPHABETICALLY"},                       // cure facet
				{Name: "brand", Sort: "ALPHABETICALLY"},                      // brand facet
			}, // end facet fields
			Filters: []graphQLFilterVariable{ // active filters
				{Name: "language", Values: []string{"en"}, Type: "LANGUAGE", FilterCondition: "AND", KeepFilterValues: false}, // English only
			}, // end filters
			NestedFilterFields: []any{},        // empty list
			NestedFilters:      []any{},        // empty list
			RangeFilterFields:  []any{},        // empty list
			RangeFilters:       []any{},        // empty list
			Sort:               "RELEVANT",     // sorting
			Language:           "en",           // language
			Countries:          []string{"US"}, // country list
			CountryLogic:       "BLACKLIST",    // blacklist behaviour
		}, // end variables
	} // end body
} // end function

// executeGraphQLSearchRequest sends one search request and returns the decoded response.
func executeGraphQLSearchRequest(requestContext context.Context, applicationLogger *debugLogger, apiHTTPClient *http.Client, configuration applicationConfiguration, pageOffset int) (graphQLSearchResponseBody, error) { // begin function
	applicationLogger.logDebug("creating API request for offset=%d size=%d", pageOffset, searchPageSize) // log intent
	encodedRequestBody, encodingError := json.Marshal(buildGraphQLSearchRequestBody(pageOffset))         // encode the body
	if encodingError != nil {                                                                            // check for failure
		return graphQLSearchResponseBody{}, fmt.Errorf("encoding request body: %w", encodingError) // fail
	} // end if
	apiRequest, requestCreationError := http.NewRequestWithContext(requestContext, http.MethodPost, henkelSearchAPIEndpointURL, bytes.NewReader(encodedRequestBody)) // build the request
	if requestCreationError != nil {                                                                                                                                 // check for failure
		return graphQLSearchResponseBody{}, fmt.Errorf("creating API request: %w", requestCreationError) // fail
	} // end if
	apiRequest.Header.Set("Accept", "*/*")                                                                 // accept any response type
	apiRequest.Header.Set("Accept-Language", "en-US,en;q=0.9")                                             // preferred languages
	apiRequest.Header.Set("Origin", "https://tdx.henkel.com")                                              // site the browser calls the API from
	apiRequest.Header.Set("Referer", "https://tdx.henkel.com/")                                            // referring page
	apiRequest.Header.Set("DNT", "1")                                                                      // do not track flag
	apiRequest.Header.Set("Sec-Fetch-Dest", "empty")                                                       // fetch metadata: destination
	apiRequest.Header.Set("Sec-Fetch-Mode", "cors")                                                        // fetch metadata: mode
	apiRequest.Header.Set("Sec-Fetch-Site", "cross-site")                                                  // fetch metadata: site relation
	apiRequest.Header.Set("sec-ch-ua", `"Not;A=Brand";v="8", "Chromium";v="150", "Google Chrome";v="150"`) // client hint: browser brands
	apiRequest.Header.Set("sec-ch-ua-mobile", "?0")                                                        // client hint: not mobile
	apiRequest.Header.Set("sec-ch-ua-platform", `"Chrome OS"`)                                             // client hint: platform
	apiRequest.Header.Set("Content-Type", "application/json")                                              // JSON body
	apiRequest.Header.Set("User-Agent", henkelUserAgentHeaderValue)                                        // browser-like agent
	apiRequest.Header.Set("subscription-key", configuration.subscriptionKey)                               // secret key (never logged)

	applicationLogger.logDebug("executing API request to %s", henkelSearchAPIEndpointURL) // log execution
	apiResponse, requestExecutionError := apiHTTPClient.Do(apiRequest)                    // send it
	if requestExecutionError != nil {                                                     // check for failure
		return graphQLSearchResponseBody{}, fmt.Errorf("executing API request: %w", requestExecutionError) // fail
	} // end if
	defer apiResponse.Body.Close()                                            // always close the body
	applicationLogger.logDebug("API response status: %s", apiResponse.Status) // log status

	if apiResponse.StatusCode != http.StatusOK { // non success status
		errorBodyPreview, _ := io.ReadAll(io.LimitReader(apiResponse.Body, 1024))                                                                  // read a short preview for diagnostics
		return graphQLSearchResponseBody{}, fmt.Errorf("unexpected API status %s, body preview: %q", apiResponse.Status, string(errorBodyPreview)) // fail
	} // end if
	return parseGraphQLSearchResponse(applicationLogger, apiResponse.Body) // decode the body
} // end function

// parseGraphQLSearchResponse decodes the JSON response body.
func parseGraphQLSearchResponse(applicationLogger *debugLogger, responseBodyReader io.Reader) (graphQLSearchResponseBody, error) { // begin function
	applicationLogger.logDebug("parsing JSON response")                                                      // log intent
	var decodedResponse graphQLSearchResponseBody                                                            // destination value
	if decodingError := json.NewDecoder(responseBodyReader).Decode(&decodedResponse); decodingError != nil { // decode as a stream
		return graphQLSearchResponseBody{}, fmt.Errorf("decoding JSON response: %w", decodingError) // fail
	} // end if
	if len(decodedResponse.Errors) > 0 { // GraphQL reported errors
		return graphQLSearchResponseBody{}, fmt.Errorf("GraphQL returned %d error(s), first: %s", len(decodedResponse.Errors), decodedResponse.Errors[0].Message) // fail
	} // end if
	applicationLogger.logDebug("parsed response: resultCount=%d productsInPage=%d", decodedResponse.Data.SearchResult.ResultCount, len(decodedResponse.Data.SearchResult.Results)) // log counts
	return decodedResponse, nil                                                                                                                                                    // success
} // end function

// fetchAllProducts requests pages until every product has been retrieved.
func fetchAllProducts(requestContext context.Context, applicationLogger *debugLogger, apiHTTPClient *http.Client, configuration applicationConfiguration) ([]henkelProductRecord, error) { // begin function
	var collectedProducts []henkelProductRecord                              // accumulates products across pages
	for pageNumber := 0; pageNumber < maximumPaginationPages; pageNumber++ { // bounded loop
		pageOffset := pageNumber * searchPageSize                                                                                           // compute offset
		pageResponse, pageError := executeGraphQLSearchRequest(requestContext, applicationLogger, apiHTTPClient, configuration, pageOffset) // fetch page
		if pageError != nil {                                                                                                               // check for failure
			return nil, pageError // fail
		} // end if
		pageProducts := pageResponse.Data.SearchResult.Results                         // products in this page
		collectedProducts = append(collectedProducts, pageProducts...)                 // append them
		totalMatchingProducts := pageResponse.Data.SearchResult.ResultCount            // total reported by the API
		if len(pageProducts) == 0 || len(collectedProducts) >= totalMatchingProducts { // finished
			break // stop paging
		} // end if
		applicationLogger.logDebug("more products available (%d of %d), requesting next page", len(collectedProducts), totalMatchingProducts) // log pagination
	} // end for
	return collectedProducts, nil // success
} // end function

// isPDFDocumentURL reports whether a URL is a valid http(s) URL pointing to a PDF.
func isPDFDocumentURL(rawURL string) (string, bool) { // begin function
	trimmedURL := strings.TrimSpace(rawURL) // remove whitespace
	if trimmedURL == "" {                   // empty
		return "", false // not usable
	} // end if
	parsedURL, parsingError := url.Parse(trimmedURL) // parse it
	if parsingError != nil || parsedURL.Host == "" { // invalid or relative
		return "", false // not usable
	} // end if
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" { // unsupported scheme
		return "", false // not usable
	} // end if
	if !strings.HasSuffix(strings.ToLower(parsedURL.Path), pdfFileExtension) { // not a PDF path
		return "", false // not usable
	} // end if
	return trimmedURL, true // usable
} // end function

// extractAllPDFDocumentURLs walks every product and document and collects PDF URLs (duplicates kept).
func extractAllPDFDocumentURLs(applicationLogger *debugLogger, allProducts []henkelProductRecord) (int, []string) { // begin function
	totalDocumentCount := 0                     // counts every document entry
	var discoveredPDFURLs []string              // all PDF URLs in discovery order
	for _, productRecord := range allProducts { // every product
		for _, documentRecord := range productRecord.Documents { // every document
			totalDocumentCount++                                  // count it
			pdfURL, isPDF := isPDFDocumentURL(documentRecord.URL) // validate the URL
			if !isPDF {                                           // skip unusable entries
				applicationLogger.logDebug("ignoring non PDF or invalid document URL %q (product %q)", documentRecord.URL, productRecord.ProductTitle) // log it
				continue                                                                                                                               // next document
			} // end if
			discoveredPDFURLs = append(discoveredPDFURLs, pdfURL) // keep it
		} // end for documents
	} // end for products
	applicationLogger.logDebug("extracted %d PDF URL(s) from %d document entries", len(discoveredPDFURLs), totalDocumentCount) // log totals
	return totalDocumentCount, discoveredPDFURLs                                                                               // return results
} // end function

// removeDuplicatePDFURLs removes repeated URLs while keeping first-seen order.
func removeDuplicatePDFURLs(applicationLogger *debugLogger, allPDFURLs []string) []string { // begin function
	alreadySeenURLs := make(map[string]struct{}, len(allPDFURLs)) // lookup set
	uniqueURLs := make([]string, 0, len(allPDFURLs))              // result list
	duplicateCount := 0                                           // counts removed duplicates
	for _, candidateURL := range allPDFURLs {                     // every URL
		if _, alreadySeen := alreadySeenURLs[candidateURL]; alreadySeen { // duplicate
			duplicateCount++ // count it
			continue         // skip it
		} // end if
		alreadySeenURLs[candidateURL] = struct{}{}    // remember it
		uniqueURLs = append(uniqueURLs, candidateURL) // keep it
	} // end for
	applicationLogger.logDebug("duplicate detection: removed=%d unique=%d", duplicateCount, len(uniqueURLs)) // log result
	return uniqueURLs                                                                                        // return unique list
} // end function

// generateSafePDFFileName converts a URL into a filename that follows the naming rules.
func generateSafePDFFileName(sourceURL string) string { // begin function
	fileStem := fallbackFileNameStem                                          // default when nothing usable remains
	if parsedURL, parsingError := url.Parse(sourceURL); parsingError == nil { // parse the URL
		originalBaseName := path.Base(parsedURL.Path)                                      // last path element (already percent-decoded)
		fileStem = strings.TrimSuffix(strings.ToLower(originalBaseName), pdfFileExtension) // lowercase and drop extension
	} // end if
	var sanitizedBuilder strings.Builder        // builds the sanitized stem
	for _, currentCharacter := range fileStem { // every character
		switch { // classify it
		case currentCharacter >= 'a' && currentCharacter <= 'z': // lowercase letter
			sanitizedBuilder.WriteRune(currentCharacter) // keep
		case currentCharacter >= '0' && currentCharacter <= '9': // digit
			sanitizedBuilder.WriteRune(currentCharacter) // keep
		case currentCharacter == '_' || currentCharacter == ' ' || currentCharacter == '-': // separators
			sanitizedBuilder.WriteRune('_') // normalize to underscore
		} // end switch (everything else is dropped)
	} // end for
	sanitizedStem := sanitizedBuilder.String()  // read the result
	for strings.Contains(sanitizedStem, "__") { // collapse repeated underscores
		sanitizedStem = strings.ReplaceAll(sanitizedStem, "__", "_") // replace pairs
	} // end for
	sanitizedStem = strings.Trim(sanitizedStem, "_") // remove leading and trailing underscores
	if sanitizedStem == "" {                         // nothing left
		sanitizedStem = fallbackFileNameStem // use fallback
	} // end if
	return sanitizedStem + pdfFileExtension // add extension
} // end function

// calculateUniqueSuffix returns a deterministic lowercase hexadecimal suffix for a URL.
func calculateUniqueSuffix(sourceURL string, suffixLength int) string { // begin function
	hashBytes := sha256.Sum256([]byte(sourceURL))          // hash the URL
	return hex.EncodeToString(hashBytes[:])[:suffixLength] // truncate the hex text
} // end function

// buildDownloadTasks assigns a unique filename to every URL, suffixing only colliding names.
func buildDownloadTasks(applicationLogger *debugLogger, uniquePDFURLs []string, outputDirectoryPath string) []pdfDownloadTask { // begin function
	urlsByBaseName := make(map[string][]string) // groups URLs sharing the same sanitized name
	for _, sourceURL := range uniquePDFURLs {   // every URL
		safeFileName := generateSafePDFFileName(sourceURL)                                     // sanitize
		applicationLogger.logDebug("filename sanitization: %s -> %s", sourceURL, safeFileName) // log it
		urlsByBaseName[safeFileName] = append(urlsByBaseName[safeFileName], sourceURL)         // group it
	} // end for
	usedFileNames := make(map[string]struct{}) // guarantees final uniqueness
	var downloadTasks []pdfDownloadTask        // result list
	for _, sourceURL := range uniquePDFURLs {  // keep discovery order
		baseFileName := generateSafePDFFileName(sourceURL) // recompute the base name
		finalFileName := baseFileName                      // start with the plain name
		if len(urlsByBaseName[baseFileName]) > 1 {         // collision between different URLs
			stem := strings.TrimSuffix(baseFileName, pdfFileExtension)                       // remove extension
			for suffixLength := uniqueSuffixHashLength; suffixLength <= 64; suffixLength++ { // lengthen until unique
				finalFileName = stem + "_" + calculateUniqueSuffix(sourceURL, suffixLength) + pdfFileExtension // add suffix
				if _, isUsed := usedFileNames[finalFileName]; !isUsed {                                        // unique now
					break // done
				} // end if
			} // end for
			applicationLogger.logDebug("filename collision for %s, using %s", baseFileName, finalFileName) // log it
		} // end if
		usedFileNames[finalFileName] = struct{}{}                                                                                                                                     // reserve the name
		downloadTasks = append(downloadTasks, pdfDownloadTask{SourceURL: sourceURL, SafeFileName: finalFileName, DestinationPath: filepath.Join(outputDirectoryPath, finalFileName)}) // add the task
	} // end for
	sort.SliceStable(downloadTasks, func(firstIndex int, secondIndex int) bool { // deterministic order
		return downloadTasks[firstIndex].SafeFileName < downloadTasks[secondIndex].SafeFileName // by filename
	}) // end sort
	return downloadTasks // return tasks
} // end function

// validatePDFFileOnDisk checks that a file is non-empty and looks like a complete PDF.
func validatePDFFileOnDisk(filePath string) (bool, string) { // begin function
	fileInformation, statError := os.Stat(filePath) // inspect the file
	if statError != nil {                           // missing or unreadable
		return false, statError.Error() // report why
	} // end if
	if fileInformation.IsDir() { // a directory is never valid
		return false, "path is a directory" // report why
	} // end if
	if fileInformation.Size() == 0 { // empty
		return false, "file is empty" // report why
	} // end if
	pdfFile, openError := os.Open(filePath) // open it
	if openError != nil {                   // failure
		return false, openError.Error() // report why
	} // end if
	defer pdfFile.Close()                                                                 // always close
	headerBuffer := make([]byte, len(pdfMagicHeaderText))                                 // space for the header
	if _, headerReadError := io.ReadFull(pdfFile, headerBuffer); headerReadError != nil { // read header
		return false, "cannot read header: " + headerReadError.Error() // report why
	} // end if
	if string(headerBuffer) != pdfMagicHeaderText { // header mismatch
		return false, "missing %PDF- header" // report why
	} // end if
	tailLength := int64(pdfEndMarkerSearchWindowBytes) // window size
	if fileInformation.Size() < tailLength {           // small file
		tailLength = fileInformation.Size() // use whole file
	} // end if
	tailBuffer := make([]byte, tailLength)                                                                                                            // space for the tail
	if _, tailReadError := pdfFile.ReadAt(tailBuffer, fileInformation.Size()-tailLength); tailReadError != nil && !errors.Is(tailReadError, io.EOF) { // read tail
		return false, "cannot read tail: " + tailReadError.Error() // report why
	} // end if
	if !bytes.Contains(tailBuffer, []byte(pdfEndMarkerText)) { // end marker missing
		return false, "missing %%EOF marker (incomplete download)" // report why
	} // end if
	return true, "valid PDF" // all checks passed
} // end function

// checkIfPDFAlreadyDownloaded reports whether a valid copy already exists.
func checkIfPDFAlreadyDownloaded(applicationLogger *debugLogger, destinationPath string) bool { // begin function
	if _, statError := os.Stat(destinationPath); statError != nil { // existence check
		if errors.Is(statError, os.ErrNotExist) { // simply absent
			applicationLogger.logDebug("existing-file check: %s does not exist", destinationPath) // log it
		} else { // another problem
			applicationLogger.logDebug("existing-file check: cannot stat %s: %v", destinationPath, statError) // log it
		} // end if
		return false // not downloaded
	} // end if
	isValid, validationReason := validatePDFFileOnDisk(destinationPath) // validate content
	if !isValid {                                                       // invalid leftovers
		applicationLogger.logDebug("existing file %s is invalid (%s), it will be downloaded again", destinationPath, validationReason) // log it
		return false                                                                                                                   // download again
	} // end if
	return true // valid copy exists
} // end function

// attemptSinglePDFDownload performs exactly one streaming download attempt.
func attemptSinglePDFDownload(requestContext context.Context, downloadHTTPClient *http.Client, downloadTask pdfDownloadTask) error { // begin function
	downloadRequest, requestCreationError := http.NewRequestWithContext(requestContext, http.MethodGet, downloadTask.SourceURL, nil) // build GET request
	if requestCreationError != nil {                                                                                                 // failure
		return fmt.Errorf("creating request: %w", requestCreationError) // fail
	} // end if
	downloadRequest.Header.Set("User-Agent", henkelUserAgentHeaderValue)              // browser-like agent
	downloadResponse, requestExecutionError := downloadHTTPClient.Do(downloadRequest) // send it (redirects followed automatically)
	if requestExecutionError != nil {                                                 // failure
		return fmt.Errorf("executing request: %w", requestExecutionError) // fail
	} // end if
	defer downloadResponse.Body.Close()               // always close the body
	if downloadResponse.StatusCode != http.StatusOK { // wrong status
		return fmt.Errorf("unexpected HTTP status %s", downloadResponse.Status) // fail
	} // end if

	temporaryFile, temporaryFileError := os.CreateTemp(filepath.Dir(downloadTask.DestinationPath), ".download_*.part") // unique temporary file
	if temporaryFileError != nil {                                                                                     // failure
		return fmt.Errorf("creating temporary file: %w", temporaryFileError) // fail
	} // end if
	temporaryFilePath := temporaryFile.Name() // remember its path
	downloadCompleted := false                // tracks success for cleanup
	defer func() {                            // cleanup on any failure
		if !downloadCompleted { // not renamed
			_ = os.Remove(temporaryFilePath) // remove partial data (best effort)
		} // end if
	}() // end deferred cleanup

	bytesWritten, copyError := io.Copy(temporaryFile, downloadResponse.Body) // stream to disk
	if copyError != nil {                                                    // interrupted
		_ = temporaryFile.Close()                          // close the file (the copy error is the one that matters)
		return fmt.Errorf("streaming body: %w", copyError) // fail
	} // end if
	if downloadResponse.ContentLength > 0 && bytesWritten != downloadResponse.ContentLength { // truncated
		_ = temporaryFile.Close()                                                                                    // close the file
		return fmt.Errorf("incomplete download: wrote %d of %d bytes", bytesWritten, downloadResponse.ContentLength) // fail
	} // end if
	if syncError := temporaryFile.Sync(); syncError != nil { // flush to disk
		_ = temporaryFile.Close()                        // close the file
		return fmt.Errorf("syncing file: %w", syncError) // fail
	} // end if
	if closeError := temporaryFile.Close(); closeError != nil { // close properly
		return fmt.Errorf("closing file: %w", closeError) // fail
	} // end if
	if isValid, validationReason := validatePDFFileOnDisk(temporaryFilePath); !isValid { // content check
		return fmt.Errorf("downloaded data is not a valid PDF: %s", validationReason) // fail
	} // end if
	if renameError := os.Rename(temporaryFilePath, downloadTask.DestinationPath); renameError != nil { // atomic publish
		return fmt.Errorf("renaming temporary file: %w", renameError) // fail
	} // end if
	downloadCompleted = true // keep the final file
	return nil               // success
} // end function

// downloadPDFDocument downloads one PDF with retries and exponential backoff.
func downloadPDFDocument(requestContext context.Context, applicationLogger *debugLogger, downloadHTTPClient *http.Client, configuration applicationConfiguration, downloadTask pdfDownloadTask) error { // begin function
	totalAttempts := configuration.maximumRetries + 1                         // first try plus retries
	var lastError error                                                       // remembers the latest failure
	for attemptNumber := 1; attemptNumber <= totalAttempts; attemptNumber++ { // attempt loop
		applicationLogger.logDebug("download start: attempt %d/%d url=%s destination=%s", attemptNumber, totalAttempts, downloadTask.SourceURL, downloadTask.DestinationPath) // log start
		lastError = attemptSinglePDFDownload(requestContext, downloadHTTPClient, downloadTask)                                                                                // try once
		if lastError == nil {                                                                                                                                                 // success
			applicationLogger.logDebug("download success: %s", downloadTask.DestinationPath) // log success
			return nil                                                                       // done
		} // end if
		applicationLogger.logDebug("download error: attempt %d/%d url=%s error=%v", attemptNumber, totalAttempts, downloadTask.SourceURL, lastError) // log failure
		if requestContext.Err() != nil {                                                                                                             // shutdown requested
			return requestContext.Err() // stop retrying
		} // end if
		if attemptNumber < totalAttempts { // retries remain
			backoffDelay := time.Duration(1<<uint(attemptNumber-1)) * time.Second                                             // 1s, 2s, 4s...
			applicationLogger.logDebug("download retry: waiting %s before retrying %s", backoffDelay, downloadTask.SourceURL) // log retry
			select {                                                                                                          // wait or cancel
			case <-time.After(backoffDelay): // delay elapsed
			case <-requestContext.Done(): // shutdown requested
				return requestContext.Err() // stop
			} // end select
		} // end if
	} // end for
	return fmt.Errorf("all %d attempts failed: %w", totalAttempts, lastError) // give up
} // end function

// downloadAllPDFDocuments runs a bounded pool of workers over all tasks.
func downloadAllPDFDocuments(requestContext context.Context, applicationLogger *debugLogger, configuration applicationConfiguration, downloadTasks []pdfDownloadTask) *downloadStatistics { // begin function
	statistics := &downloadStatistics{}                                                        // shared counters
	downloadHTTPClient := &http.Client{Timeout: configuration.downloadTimeout}                 // client with a timeout (redirects followed, max 10)
	taskChannel := make(chan pdfDownloadTask)                                                  // work queue
	var workerGroup sync.WaitGroup                                                             // waits for all workers
	for workerNumber := 1; workerNumber <= configuration.concurrentDownloads; workerNumber++ { // start workers
		workerGroup.Add(1)                 // register the worker
		go func(currentWorkerNumber int) { // worker body
			defer workerGroup.Done()                // unregister when finished
			for downloadTask := range taskChannel { // receive tasks
				if requestContext.Err() != nil { // shutdown requested
					atomic.AddInt64(&statistics.cancelledCount, 1) // count it
					continue                                       // drain remaining tasks
				} // end if
				if checkIfPDFAlreadyDownloaded(applicationLogger, downloadTask.DestinationPath) { // valid copy exists
					applicationLogger.logDebug("skipped (already exists): %s", downloadTask.DestinationPath) // log skip
					atomic.AddInt64(&statistics.skippedCount, 1)                                             // count it
					continue                                                                                 // next task
				} // end if
				if downloadError := downloadPDFDocument(requestContext, applicationLogger, downloadHTTPClient, configuration, downloadTask); downloadError != nil { // download failed
					applicationLogger.logDebug("download failure: worker=%d url=%s error=%v", currentWorkerNumber, downloadTask.SourceURL, downloadError) // log failure
					if requestContext.Err() != nil {                                                                                                      // caused by shutdown
						atomic.AddInt64(&statistics.cancelledCount, 1) // count as cancelled
					} else { // real failure
						atomic.AddInt64(&statistics.failedCount, 1) // count as failed
					} // end if
					continue // other downloads continue
				} // end if
				atomic.AddInt64(&statistics.downloadedCount, 1) // count success
			} // end for
		}(workerNumber) // pass the worker number
	} // end for workers
	for _, downloadTask := range downloadTasks { // feed all tasks (each filename appears once, so workers never write the same file)
		taskChannel <- downloadTask // hand over a task
	} // end for
	close(taskChannel) // signal that no more tasks will arrive
	workerGroup.Wait() // wait for all workers
	return statistics  // return counters
} // end function

// logDownloadSummary prints the final statistics.
func logDownloadSummary(applicationLogger *debugLogger, totalProducts int, totalDocuments int, totalUniquePDFURLs int, statistics *downloadStatistics, outputDirectoryPath string) { // begin function
	absoluteDirectoryPath, absoluteError := filepath.Abs(outputDirectoryPath) // resolve a full path
	if absoluteError != nil {                                                 // fall back to the relative path
		absoluteDirectoryPath = outputDirectoryPath // use as is
	} // end if
	applicationLogger.logDebug("================ FINAL SUMMARY ================")                               // header
	applicationLogger.logDebug("total products discovered : %d", totalProducts)                                 // products
	applicationLogger.logDebug("total documents discovered: %d", totalDocuments)                                // documents
	applicationLogger.logDebug("total unique PDF URLs     : %d", totalUniquePDFURLs)                            // unique URLs
	applicationLogger.logDebug("successfully downloaded   : %d", atomic.LoadInt64(&statistics.downloadedCount)) // downloaded
	applicationLogger.logDebug("skipped (already present) : %d", atomic.LoadInt64(&statistics.skippedCount))    // skipped
	applicationLogger.logDebug("failed downloads          : %d", atomic.LoadInt64(&statistics.failedCount))     // failed
	applicationLogger.logDebug("cancelled (shutdown)      : %d", atomic.LoadInt64(&statistics.cancelledCount))  // cancelled
	applicationLogger.logDebug("PDF directory location    : %s", absoluteDirectoryPath)                         // location
	applicationLogger.logDebug("===============================================")                               // footer
} // end function
