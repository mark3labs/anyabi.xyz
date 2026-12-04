// main.go
package main

//go:generate go run ./codegen/gen_apis.go
//go:generate go run ./codegen/gen_chain_ids.go
//go:generate go run ./codegen/gen_blockscout_apis.go
//go:generate go fmt ./apis_generated.go
//go:generate go fmt ./chain_ids_generated.go
//go:generate go fmt ./blockscout_apis_generated.go

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/getsentry/sentry-go"
	"github.com/joho/godotenv"
	_ "github.com/mark3labs/anyabi.xyz/migrations"
	"github.com/mark3labs/anyabi.xyz/views"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/plugins/migratecmd"
	"github.com/starfederation/datastar-go/datastar"
)

type GetABISignals struct {
	Address string `json:"address"`
	ChainId string `json:"chainId"`
}

type EtherscanResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Result  []struct {
		SourceCode           string `json:"SourceCode"`
		ABI                  string `json:"ABI"`
		ContractName         string `json:"ContractName"`
		CompilerVersion      string `json:"CompilerVersion"`
		OptimizationUsed     string `json:"OptimizationUsed"`
		Runs                 string `json:"Runs"`
		ConstructorArguments string `json:"ConstructorArguments"`
		EVMVersion           string `json:"EVMVersion"`
		Library              string `json:"Library"`
		LicenseType          string `json:"LicenseType"`
		Proxy                string `json:"Proxy"`
		Implementation       string `json:"Implementation"`
		SwarmSource          string `json:"SwarmSource"`
	} `json:"result"`
}

type EtherscanResponseNonStandard struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Result  struct {
		SourceCode           string `json:"SourceCode"`
		ABI                  string `json:"ABI"`
		ContractName         string `json:"ContractName"`
		CompilerVersion      string `json:"CompilerVersion"`
		OptimizationUsed     string `json:"OptimizationUsed"`
		Runs                 string `json:"Runs"`
		ConstructorArguments string `json:"ConstructorArguments"`
		EVMVersion           string `json:"EVMVersion"`
		Library              string `json:"Library"`
		LicenseType          string `json:"LicenseType"`
		Proxy                string `json:"Proxy"`
		Implementation       string `json:"Implementation"`
		SwarmSource          string `json:"SwarmSource"`
	} `json:"result"`
}

// SourcifyResponse is the subset of the Sourcify API v2 contract lookup
// (GET /v2/contract/{chainId}/{address}?fields=abi,compilation.name) we use.
type SourcifyResponse struct {
	Abi         []map[string]interface{} `json:"abi"`
	Compilation struct {
		Name string `json:"name"`
	} `json:"compilation"`
}

func main() {
	if err := godotenv.Load("./.env"); err != nil {
		log.Println("No .env file found")
	}
	sentry.Init(sentry.ClientOptions{
		Dsn: os.Getenv("SENTRY_DSN"),
	})
	defer sentry.Flush(time.Second * 5)

	app := pocketbase.New()

	// loosely check if it was executed using "go run"
	isGoRun := strings.HasPrefix(os.Args[0], os.TempDir())

	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		// enable auto creation of migration files when making collection changes in the Admin UI
		// (the isGoRun check is to enable it only during development)
		Automigrate: isGoRun,
		// Sets the directory where the migration files will be stored (default to "migrations")
		Dir: "migrations",
	})

	// Networks offered in the UI, sorted by name, and their names by chain id
	chains := views.Chains(ChainIDs)
	chainNames := make(map[string]string, len(chains))
	for _, chain := range chains {
		chainNames[chain.ID] = chain.Name
	}

	// Client IPs that are refused, kept current as the list changes
	var bans banList
	bans.watch(app)

	app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		// Rate limits and the ban list (see protect.go). A failure here is
		// reported, but doesn't keep the site from starting.
		if err := applyProtectionSettings(app); err != nil {
			log.Println("Error applying rate limit settings:", err)
			sentry.CaptureException(err)
		}
		if err := bans.reload(app); err != nil {
			log.Println("Error loading banned IPs:", err)
			sentry.CaptureException(err)
		}

		// The site's own routes refuse banned IPs. PocketBase's dashboard and
		// API stay reachable, so a ban made by mistake can always be removed.
		site := e.Router.Group("")
		site.BindFunc(bans.block)

		// The page lists every network and the static assets are plain text,
		// so compress them (the page shrinks from ~500 KB to ~20 KB).
		site.GET(
			"/",
			func(c *core.RequestEvent) error {
				return Render(c, http.StatusOK, views.Index(chains))
			},
		).Bind(apis.Gzip())
		site.GET(
			"/static/{path...}",
			apis.Static(os.DirFS("./static"), false),
		).Bind(apis.Gzip())

		site.GET("/get-abi", func(c *core.RequestEvent) error {
			// Set a longer timeout for the context
			ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
			defer cancel()

			// Use the new context for the request
			c.Request = c.Request.WithContext(ctx)

			sse := datastar.NewSSE(c.Response, c.Request)

			var store GetABISignals
			if err := datastar.ReadSignals(c.Request, &store); err != nil {
				log.Println("Error reading signals:", err)
				sse.ConsoleError(errors.New("error reading signals"))
				return nil
			}

			// ReadSignals no longer fails when the request carries no signals,
			// so bail out here instead of sending empty lookups to every explorer.
			if store.Address == "" || store.ChainId == "" {
				sse.PatchElementTempl(views.Start())
				return nil
			}

			chain, ok := chainNames[store.ChainId]
			if !ok {
				chain = "chain " + store.ChainId
			}

			// Get ABI from database using the struct fields
			name, abi, err := getABI(app, store.ChainId, store.Address)
			if err != nil {
				sse.PatchElementTempl(views.NotFound(store.Address, chain))
				return nil
			}

			sse.PatchElementTempl(views.Result(views.ResultProps{
				Name:    name,
				Address: store.Address,
				Chain:   chain,
				ABI:     abi,
			}))
			return nil
		})

		// GET ABI
		site.GET("/api/get-abi/{chainId}/{address}", func(e *core.RequestEvent) error {
			userIp := e.RealIP()
			log.Println("User IP: ", userIp)
			address := common.HexToAddress(e.Request.PathValue("address")).String()

			log.Println("Fetching ABI...")
			name, abi, err := getABI(app, e.Request.PathValue("chainId"), address)
			if err != nil {
				log.Println(err)
				return e.NotFoundError("ABI not found", nil)
			}
			abi = normalizeAbi(abi)
			return writeJSON(
				e,
				http.StatusOK,
				map[string]interface{}{"name": name, "abi": abi},
			)
		})

		// GET ABI .json
		site.GET("/api/get-abi/{chainId}/{address}/abi.json", func(c *core.RequestEvent) error {
			address := common.HexToAddress(c.Request.PathValue("address")).String()

			_, abi, err := getABI(app, c.Request.PathValue("chainId"), address)
			if err != nil {
				return c.NotFoundError("ABI not found", nil)
			}
			abi = normalizeAbi(abi)
			return writeJSON(c, http.StatusOK, abi)
		})

		// POST ABI decode calldata
		site.POST("/api/get-abi/{chainId}/{address}/decode", func(c *core.RequestEvent) error {
			address := common.HexToAddress(c.Request.PathValue("address")).String()

			name, abi, err := getABI(app, c.Request.PathValue("chainId"), address)
			if err != nil {
				return writeJSON(
					c,
					http.StatusNotFound,
					map[string]interface{}{"error": err.Error()},
				)
			}
			abi = normalizeAbi(abi)

			var request struct {
				CallData string `json:"calldata"`
			}

			if err := c.BindBody(&request); err != nil {
				return err
			}

			// decode txInput method signature
			decodedSig, err := hex.DecodeString(request.CallData[2:10])
			if err != nil {
				sentry.CaptureException(err)
				fmt.Fprintf(
					os.Stderr,
					"Error decoding signature: %v\n",
					err,
				)
				return err
			}

			// decode txInput Payload
			callDataArgs, err := hex.DecodeString(request.CallData[10:])
			if err != nil {
				sentry.CaptureException(err)
				fmt.Fprintf(os.Stderr, "Error decoding data: %v\n", err)
				return err
			}

			stringAbi, _ := json.Marshal(abi)

			metadata := &bind.MetaData{ABI: string(stringAbi)}
			ABI, err := metadata.GetAbi()
			if err != nil {
				sentry.CaptureException(err)
				fmt.Fprintf(os.Stderr, "Error parsing ABI: %v\n", err)
				return err
			}

			method, err := ABI.MethodById(decodedSig)
			if err != nil {
				sentry.CaptureException(err)
				fmt.Fprintf(os.Stderr, "Error finding method: %v\n", err)
				return err
			}

			data := make(map[string]interface{})
			err = method.Inputs.UnpackIntoMap(data, callDataArgs)
			if err != nil {

				sentry.CaptureException(err)
				fmt.Fprintf(os.Stderr, "Error unpacking values: %v\n", err)
				return err
			}

			return writeJSON(
				c,
				http.StatusOK,
				map[string]interface{}{
					"name": name,
					"abi":  abi,
					"args": data,
				},
			)
		},
		)

		return e.Next()
	})

	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

// writeJSON writes data as a JSON response encoded with encoding/json.
//
// Since v0.40 PocketBase's e.JSON() serializes with encoding/json/v2, which
// emits map keys in random order and fixed-size byte arrays (bytes32, bytes4,
// uint8[N], ...) as base64 strings. Pre-encoding the payload here keeps the
// wire format of the API stable: sorted keys and byte arrays as number arrays.
func writeJSON(e *core.RequestEvent, status int, data any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return e.JSON(status, json.RawMessage(body))
}

// Render renders a templ.Component with the given status code
func Render(e *core.RequestEvent, statusCode int, t templ.Component) error {
	buf := templ.GetBuffer()
	defer templ.ReleaseBuffer(buf)

	if err := t.Render(e.Request.Context(), buf); err != nil {
		return err
	}

	e.Response.Header().Set("Content-Type", "text/html")
	e.Response.WriteHeader(statusCode)
	_, err := e.Response.Write(buf.Bytes())
	return err
}

func getABI(
	app *pocketbase.PocketBase,
	chainId, address string,
) (string, []map[string]interface{}, error) {
	// Try to fetch cached ABI first
	log.Println("Fetching cached ABI...")
	name, abi, err := getCachedABI(app, chainId, address)
	if err != nil {
		log.Println(err)
		return "", nil, err
	}
	if abi != nil {
		log.Println("Cached ABI found")
		return cleanName(name), abi, nil
	}

	log.Println("Fetching ABI from Etherscan V2...")
	name, abi, _ = getAbiFromEtherscanV2(app, chainId, address)
	if abi != nil {
		err := saveABI(app, chainId, address, name, abi)
		if err != nil {
			sentry.CaptureException(err)
			log.Println(err)
		}
		log.Println("ABI found on Etherscan V2")
		return cleanName(name), abi, nil
	}

	// Add Blockscout check here
	log.Println("Fetching ABI from Blockscout...")
	name, abi, _ = getAbiFromBlockscout(chainId, address)
	if abi != nil {
		err := saveABI(app, chainId, address, name, abi)
		if err != nil {
			sentry.CaptureException(err)
			log.Println(err)
		}
		log.Println("ABI found on Blockscout")
		return cleanName(name), abi, nil
	}

	log.Println("Fetching ABI from Routescan...")
	name, abi, _ = getAbiFromRoutescan(chainId, address)
	if abi != nil {
		err := saveABI(app, chainId, address, name, abi)
		if err != nil {
			sentry.CaptureException(err)
			log.Println(err)
		}
		log.Println("ABI found on Routescan")
		return cleanName(name), abi, nil
	}

	// Try to fetch ABI from Sourcify (exact or partial match)
	log.Println("Fetching ABI from Sourcify...")
	name, abi, _ = getAbiFromSourcify(chainId, address)
	if abi != nil {
		err := saveABI(app, chainId, address, name, abi)
		if err != nil {
			sentry.CaptureException(err)
			log.Println(err)
		}
		log.Println("ABI found on Sourcify")
		return cleanName(name), abi, nil
	}

	return "", nil, errors.New("ABI not found")
}

func getCachedABI(
	app *pocketbase.PocketBase,
	chainId, address string,
) (string, []map[string]interface{}, error) {
	records, err := app.FindAllRecords("abis", dbx.NewExp("chainid = {:chainid} and address = {:address}", dbx.Params{"chainid": chainId, "address": address}))
	if err != nil || len(records) == 0 {
		return "", nil, err
	}
	abiString := records[0].GetString("abi")
	var abiJson []map[string]interface{}
	err = json.Unmarshal([]byte(abiString), &abiJson)
	if err != nil {
		sentry.CaptureException(err)
		return "", nil, err
	}
	return records[0].GetString("name"), abiJson, nil
}

func getEtherscanV1Key(app core.App, chainId uint64) string {
	// First check environment variable
	envKey := os.Getenv(fmt.Sprintf("CHAIN_%d_ETHERSCAN_KEY", chainId))
	if envKey != "" {
		return envKey
	}

	// If not found in env, check the etherscanKeys collection
	record, err := app.FindFirstRecordByData("etherscanKeys", "chainId", chainId)
	if err != nil {
		return "NONE"
	}

	return record.GetString("key")
}

func getEtherscanV2Key(app core.App) string {
	// Get the Etherscan key for chain ID 1 (Ethereum mainnet)
	envKey := os.Getenv("CHAIN_1_ETHERSCAN_KEY")
	if envKey != "" {
		return envKey
	}

	// If not found in env, check the etherscanKeys collection
	record, err := app.FindFirstRecordByData("etherscanKeys", "chainId", uint64(1))
	if err != nil {
		return "NONE"
	}

	return record.GetString("key")
}

func getAbiFromEtherscanV2(
	app core.App,
	chainId, address string,
) (string, []map[string]interface{}, error) {
	apiKey := getEtherscanV2Key(app)
	apiUrl := fmt.Sprintf(
		"https://api.etherscan.io/v2/api?chainid=%s&module=contract&action=getsourcecode&address=%s&apikey=%s",
		chainId,
		address,
		apiKey,
	)
	log.Println(apiUrl)

	// Send GET request to Etherscan V2 API
	response, err := http.Get(apiUrl)
	if err != nil {
		return "", nil, err
	}
	defer response.Body.Close()

	// Read response body
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return "", nil, err
	}

	// Unmarshal response body JSON into interface{} type
	var result EtherscanResponse
	err = json.Unmarshal(responseBody, &result)
	if err != nil {
		return "", nil, err
	}

	if len(result.Result) == 0 || result.Result[0].ContractName == "" {
		return "", nil, fmt.Errorf("no contract found")
	}

	// Extract ABI from interface{} type
	var abiJson []map[string]interface{}
	err = json.Unmarshal([]byte(result.Result[0].ABI), &abiJson)
	if err != nil {
		sentry.CaptureException(err)
		return "", nil, err
	}

	return result.Result[0].ContractName, abiJson, nil
}

func getAbiFromRoutescan(
	chainId, address string,
) (string, []map[string]interface{}, error) {
	routeScanUrl := fmt.Sprintf(
		"https://api.routescan.io/v2/network/mainnet/evm/%s/etherscan/api",
		chainId,
	)
	apiUrl := fmt.Sprintf(
		"%s?module=contract&action=getsourcecode&address=%s&apikey=%s",
		routeScanUrl,
		address,
		os.Getenv("CHAIN_"+chainId+"_ETHERSCAN_KEY"),
	)

	// Send GET request to Etherscan API
	response, err := http.Get(apiUrl)
	if err != nil {
		return "", nil, err
	}
	defer response.Body.Close()

	// Read response body
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return "", nil, err
	}

	// Unmarshal response body JSON into interface{} type
	var result EtherscanResponse
	err = json.Unmarshal(responseBody, &result)
	if err != nil {
		return "", nil, err
	}

	if len(result.Result) < 1 {
		return "", nil, errors.New("not found")
	}

	// Extract ABI from interface{} type
	var abiJson []map[string]interface{}
	err = json.Unmarshal([]byte(result.Result[0].ABI), &abiJson)
	if err != nil {
		return "", nil, err
	}

	return result.Result[0].ContractName, abiJson, nil
}

func getAbiFromSourcify(
	chainId, address string,
) (string, []map[string]interface{}, error) {
	// Sourcify API v2 (v1 and the repo.sourcify.dev file paths were removed).
	// It returns the best available match, exact or partial, in a single call.
	apiUrl := fmt.Sprintf(
		"https://sourcify.dev/server/v2/contract/%s/%s?fields=abi,compilation.name",
		url.PathEscape(chainId),
		url.PathEscape(address),
	)

	// Send GET request to Sourcify API
	response, err := http.Get(apiUrl)
	if err != nil {
		return "", nil, err
	}
	defer response.Body.Close()

	// Unverified contracts (and unsupported chains) are reported as non-200
	if response.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("sourcify: unexpected status %d", response.StatusCode)
	}

	// Read response body
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return "", nil, err
	}

	var result SourcifyResponse
	err = json.Unmarshal(responseBody, &result)
	if err != nil {
		return "", nil, err
	}

	return result.Compilation.Name, result.Abi, nil
}

func saveABI(
	app *pocketbase.PocketBase,
	chainid, address, name string,
	abi []map[string]interface{},
) error {
	collection, err := app.FindCollectionByNameOrId("abis")
	if err != nil {
		return err
	}

	// Convert ABI to JSON string with no whitespace
	abiBytes, err := json.Marshal(abi)
	if err != nil {
		return err
	}

	// Unmarshal back to remove any formatting/whitespace
	var compactAbi []map[string]interface{}
	if err := json.Unmarshal(abiBytes, &compactAbi); err != nil {
		return err
	}

	record := core.NewRecord(collection)
	record.Set("chainId", chainid)
	record.Set("address", address)
	record.Set("name", name)
	record.Set("abi", compactAbi) // Store the compact version

	if err := app.Save(record); err != nil {
		return err
	}

	return nil
}

func cleanName(name string) string {
	if strings.Contains(name, ":") {
		return strings.Split(name, ":")[1]
	} else {
		return name
	}
}

func getAbiFromBlockscout(
	chainId, address string,
) (string, []map[string]interface{}, error) {
	// Check if we have a Blockscout API for this chain
	apiUrl, exists := blockscoutConfig[chainId]
	if !exists {
		return "", nil, fmt.Errorf("no blockscout API for chain %s", chainId)
	}

	url := fmt.Sprintf(
		"%s?module=contract&action=getsourcecode&address=%s",
		apiUrl,
		address,
	)
	log.Println(url)

	// Send GET request to Blockscout API
	response, err := http.Get(url)
	if err != nil {
		return "", nil, err
	}
	defer response.Body.Close()

	// Read response body
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return "", nil, err
	}

	// Try standard format first
	var result EtherscanResponse
	err = json.Unmarshal(responseBody, &result)
	if err == nil && len(result.Result) > 0 && result.Result[0].ABI != "" {
		var abiJson []map[string]interface{}
		err = json.Unmarshal([]byte(result.Result[0].ABI), &abiJson)
		if err == nil {
			return result.Result[0].ContractName, abiJson, nil
		}
	}

	// Try non-standard format
	var nonStandardResult EtherscanResponseNonStandard
	err = json.Unmarshal(responseBody, &nonStandardResult)
	if err == nil && nonStandardResult.Result.ABI != "" {
		var abiJson []map[string]interface{}
		err = json.Unmarshal([]byte(nonStandardResult.Result.ABI), &abiJson)
		if err == nil {
			return nonStandardResult.Result.ContractName, abiJson, nil
		}
	}

	return "", nil, fmt.Errorf("unable to get ABI from Blockscout")
}

func normalizeAbi(abi []map[string]interface{}) []map[string]interface{} {
	newAbi := []map[string]interface{}{}
	// loop through each item in the array and if "type" == "function" make sure any "outputs" parameter exists. If not set "outputs" to []
	for _, item := range abi {
		if item["type"] == "function" {
			if _, ok := item["outputs"]; !ok {
				item["outputs"] = []map[string]interface{}{}
			}
		}
		newAbi = append(newAbi, item)
	}

	return newAbi
}
