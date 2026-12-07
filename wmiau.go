package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/jmoiron/sqlx"
	"github.com/mdp/qrterminal/v3"
	"github.com/patrickmn/go-cache"
	"github.com/rs/zerolog/log"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/net/proxy"
)

var historySyncSem = make(chan struct{}, 3)

type trimRequest struct {
	userID  string
	chatJID string
	limit   int
}

var trimDebouncer = make(map[string]*time.Timer)
var trimMu sync.Mutex

// Semáforo por usuário para chamadas de webhook: limita quantas entregas
// HTTP concorrem por instância. O excesso aguarda (backpressure) em vez de
// explodir em goroutines ilimitadas durante outage do receptor.
const webhookMaxInflightPerUser = 20

var (
	webhookSemaMu sync.Mutex
	webhookSemas  = make(map[string]chan struct{})
)

func webhookSemaFor(userID string) chan struct{} {
	webhookSemaMu.Lock()
	defer webhookSemaMu.Unlock()
	sema, ok := webhookSemas[userID]
	if !ok {
		sema = make(chan struct{}, webhookMaxInflightPerUser)
		webhookSemas[userID] = sema
	}
	return sema
}

// webhookAcquireTimeoutSeconds limita quanto tempo uma entrega aguarda vaga no
// semáforo do usuário. Sem timeout, um outage do receptor preenche os 20 slots
// (cada retry dorme minutos) e as entregas seguintes travam para sempre —
// inclusive no shutdown, que nunca termina.
const webhookAcquireTimeoutSeconds = 30

// webhookAcquireTimeout tenta adquirir vaga com timeout e observando o shutdown.
// Retorna ok=false quando deve escoar direto para DLQ em vez de bloquear.
func webhookAcquireTimeout(userID string, timeout time.Duration) (release func(), ok bool) {
	sema := webhookSemaFor(userID)
	select {
	case sema <- struct{}{}:
		return func() { <-sema }, true
	case <-time.After(timeout):
		return nil, false
	case <-shutdownCh:
		return nil, false
	}
}

// shedToDLQ preserva um evento que nem chegou a tentar o HTTP (semáforo cheio
// ou shutdown em andamento). Destino preferencial: outbox (retry contínuo);
// fallback legado (DLQ Rabbit -> spool) se o DB estiver fora.
func shedToDLQ(webhookurl string, data map[string]string, userID, reason string) {
	deliveryStats.webhookShed.Add(1)
	if shutdownStarted() {
		deliveryStats.webhookShedShutdown.Add(1)
	} else {
		deliveryStats.webhookShedFull.Add(1)
	}
	log.Error().Str("url", webhookurl).Str("userID", userID).Str("reason", reason).
		Msg("Webhook sem tentativa HTTP, persistindo...")
	if outboxDB != nil {
		if err := enqueueOutbox(outboxDB, userID, webhookurl, data, reason); err == nil {
			return
		} else {
			log.Error().Err(err).Str("userID", userID).Msg("Outbox indisponível, caindo para DLQ legada...")
		}
	}
	errPayload := WebhookErrorPayload{
		URL:          webhookurl,
		Payload:      stringMapToInterface(data),
		UserID:       userID,
		AttemptTime:  time.Now(),
		ErrorMessage: reason,
	}
	preserveDLQ("data", func() error { return PublishDataErrorToQueue(errPayload) }, userID, errPayload)
}

// receiptChunkSize resolve o tamanho máximo de MessageIDs por POST de
// ReadReceipt. Default 10, limites 1-50. Env WEBHOOK_RECEIPT_CHUNK_SIZE ou
// flag -receiptchunksize têm precedência sobre o default.
func receiptChunkSize() int {
	if webhookReceiptChunkSize != nil && *webhookReceiptChunkSize >= 1 && *webhookReceiptChunkSize <= 50 {
		return *webhookReceiptChunkSize
	}
	return 10
}

// splitIDs fatia ids em lotes de no máximo size (função pura, testável).
func splitIDs(ids []string, size int) [][]string {
	if size <= 0 {
		size = 10
	}
	if len(ids) == 0 {
		return nil
	}
	var chunks [][]string
	for i := 0; i < len(ids); i += size {
		end := i + size
		if end > len(ids) {
			end = len(ids)
		}
		chunks = append(chunks, ids[i:end])
	}
	return chunks
}

// sendReceiptChunks envia um ReadReceipt fatiado em N POSTs de até chunkSize
// IDs. Cada lote leva chunkIndex/chunkTotal/messageCount no top-level para
// correlação, sem quebrar o contrato (type/state/event.MessageIDs intactos).
// Evita que um lote de 30 IDs prenda o receptor lento até o timeout de 30s.
func sendReceiptChunks(mycli *MyClient, basePostmap map[string]interface{}, evt *events.Receipt, state string, chunkSize int) {
	chunks := splitIDs(evt.MessageIDs, chunkSize)
	if len(chunks) <= 1 {
		basePostmap["type"] = "ReadReceipt"
		basePostmap["state"] = state
		sendEventWithWebHook(mycli, basePostmap, "")
		return
	}
	for i, ids := range chunks {
		chunkEvt := *evt
		chunkEvt.MessageIDs = ids
		chunkMap := make(map[string]interface{}, len(basePostmap)+4)
		for k, v := range basePostmap {
			chunkMap[k] = v
		}
		chunkMap["type"] = "ReadReceipt"
		chunkMap["state"] = state
		chunkMap["event"] = chunkEvt
		chunkMap["chunkIndex"] = i + 1
		chunkMap["chunkTotal"] = len(chunks)
		chunkMap["messageCount"] = len(ids)
		log.Info().
			Str("userID", mycli.userID).
			Str("chat", evt.Chat.String()).
			Int("chunk", i+1).
			Int("total", len(chunks)).
			Int("count", len(ids)).
			Msg("ReadReceipt fatiado (evita timeout do receptor)")
		sendEventWithWebHook(mycli, chunkMap, "")
	}
}

// db field declaration as *sqlx.DB
type MyClient struct {
	WAClient         *whatsmeow.Client
	userID           string
	token            string
	subMu            sync.RWMutex
	subscriptions    []string
	db               *sqlx.DB
	s                *server
	appStateRecovery *appStateRecovery
	eventQueue       chan eventJob
	bulkQueue        chan eventJob
}

func (mycli *MyClient) setSubscriptions(subscriptions []string) {
	mycli.subMu.Lock()
	mycli.subscriptions = subscriptions
	mycli.subMu.Unlock()
}

func (mycli *MyClient) getSubscriptions() []string {
	mycli.subMu.RLock()
	defer mycli.subMu.RUnlock()
	return mycli.subscriptions
}

func sendToUserWebHook(webhookurl string, path string, jsonData []byte, userID string, token string) {

	instance_name := ""
	userinfo, found := userinfocache.Get(token)
	if found {
		instance_name = userinfo.(Values).Get("Name")
	}
	data := map[string]string{
		"jsonData":     string(jsonData),
		"userID":       userID,
		"instanceName": instance_name,
	}

	log.Debug().Interface("webhookData", data).Msg("Data being sent to webhook")

	if webhookurl != "" {
		log.Info().Str("url", webhookurl).Msg("Calling user webhook")

		// O slot do semáforo por usuário é gerenciado dentro de
		// callHook/callHookFile (adquirido só durante os POSTs, liberado nos
		// backoffs). Aqui só despachamos em background rastreado.
		if path == "" {
			trackBackground(func() {
				callHook(webhookurl, data, userID)
			})
		} else {
			// Chamar em background para não bloquear o handler
			trackBackground(func() {
				if err := callHookFile(webhookurl, data, userID, path); err != nil {
					log.Error().Err(err).Msg("Error calling hook file")
				}
			})
		}
	} else {
		log.Warn().Str("userid", userID).Msg("No webhook set for user")
	}
}

func updateAndGetUserSubscriptions(mycli *MyClient) ([]string, error) {
	// Get updated events from cache/database
	currentEvents := ""
	userinfo2, found2 := userinfocache.Get(mycli.token)
	if found2 {
		currentEvents = userinfo2.(Values).Get("Events")
	} else {
		// If not in cache, get from database
		if err := mycli.db.Get(&currentEvents, "SELECT events FROM users WHERE id=$1", mycli.userID); err != nil {
			log.Warn().Err(err).Str("userID", mycli.userID).Msg("Could not get events from DB")
			return nil, err // Propagate the error
		}
	}

	// Update client subscriptions if changed
	eventarray := strings.Split(currentEvents, ",")
	var subscribedEvents []string
	if len(eventarray) == 1 && eventarray[0] == "" {
		subscribedEvents = []string{}
	} else {
		for _, arg := range eventarray {
			arg = strings.TrimSpace(arg)
			if arg != "" && Find(supportedEventTypes, arg) {
				subscribedEvents = append(subscribedEvents, arg)
			}
		}
	}

	// Update the client subscriptions
	mycli.setSubscriptions(subscribedEvents)

	return subscribedEvents, nil
}

func getUserWebhookUrl(mycli *MyClient) string {
	if myuserinfo, found := userinfocache.Get(mycli.token); found {
		if v, ok := myuserinfo.(Values); ok {
			return v.Get("Webhook")
		}
	}
	// Fallback ao banco quando o cache foi invalidado (evita drop falso).
	log.Warn().Str("userID", mycli.userID).Msg("User info not in cache, falling back to DB for webhook URL")
	var webhookurl string
	q := mycli.db.Rebind("SELECT webhook FROM users WHERE token=?")
	if err := mycli.db.Get(&webhookurl, q, mycli.token); err != nil {
		log.Warn().Err(err).Str("userID", mycli.userID).Msg("Could not get webhook URL from DB")
		return ""
	}
	return webhookurl
}

func sendEventWithWebHook(mycli *MyClient, postmap map[string]interface{}, path string) {
	eventType, ok := postmap["type"].(string)
	if !ok {
		log.Error().Msg("Event type is not a string in postmap")
		return
	}

	// Apenas o webhook do usuário recebe eventos (dispatch global removido).

	// Get updated events from cache/database
	subscribedEvents, err := updateAndGetUserSubscriptions(mycli)
	if err != nil {
		// Nunca descartar o evento por uma falha momentânea de cache/DB. Usa a
		// última lista conhecida e, se nunca foi carregada, entrega (at-least-once).
		subscribedEvents = mycli.getSubscriptions()
		if len(subscribedEvents) == 0 {
			subscribedEvents = []string{"All"}
		}
		deliveryStats.subscriptionFallback.Add(1)
		log.Warn().
			Err(err).
			Str("userID", mycli.userID).
			Strs("fallbackEvents", subscribedEvents).
			Msg("Could not refresh subscriptions; using fallback instead of dropping event")
	}

	// Log subscription details for debugging
	log.Debug().
		Str("userID", mycli.userID).
		Str("eventType", eventType).
		Strs("subscribedEvents", subscribedEvents).
		Msg("Checking event subscription")

	// Check if the current event is in the subscriptions
	checkIfSubscribedInEvent := checkIfSubscribedToEvent(subscribedEvents, eventType, mycli.userID)
	if !checkIfSubscribedInEvent {
		return
	}

	jsonData, err := json.Marshal(postmap)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal postmap to JSON")
		return
	}

	webhookurl := getUserWebhookUrl(mycli)

	sendToUserWebHook(webhookurl, path, jsonData, mycli.userID, mycli.token)
}

func checkIfSubscribedToEvent(subscribedEvents []string, eventType string, userId string) bool {
	if !Find(subscribedEvents, eventType) && !Find(subscribedEvents, "All") {
		log.Warn().
			Str("type", eventType).
			Strs("subscribedEvents", subscribedEvents).
			Str("userID", userId).
			Msg("Skipping webhook. Not subscribed for this type")
		return false
	}
	return true
}

// Connects to Whatsapp Websocket on server startup if last state was connected
func (s *server) connectOnStartup() {
	rows, err := s.db.Queryx("SELECT id,name,token,jid,webhook,events,proxy_url,COALESCE(history, 0) as history FROM users WHERE connected=1")
	if err != nil {
		log.Error().Err(err).Msg("DB Problem")
		return
	}
	defer rows.Close()
	for rows.Next() {
		txtid := ""
		token := ""
		jid := ""
		name := ""
		webhook := ""
		events := ""
		proxy_url := ""
		var history int
		err = rows.Scan(&txtid, &name, &token, &jid, &webhook, &events, &proxy_url, &history)
		if err != nil {
			log.Error().Err(err).Msg("DB Problem")
			return
		} else {
			log.Info().Str("token", token).Msg("Connect to Whatsapp on startup")
			v := Values{map[string]string{
				"Id":      txtid,
				"Name":    name,
				"Jid":     jid,
				"Webhook": webhook,
				"Token":   token,
				"Proxy":   proxy_url,
				"Events":  events,
				"History": fmt.Sprintf("%d", history),
			}}
			userinfocache.Set(token, v, cache.NoExpiration)
			// Gets and set subscription to webhook events
			eventarray := strings.Split(events, ",")

			var subscribedEvents []string
			if len(eventarray) == 1 && eventarray[0] == "" {
				subscribedEvents = []string{}
			} else {
				for _, arg := range eventarray {
					if !Find(supportedEventTypes, arg) {
						log.Warn().Str("Type", arg).Msg("Event type discarded")
						continue
					}
					if !Find(subscribedEvents, arg) {
						subscribedEvents = append(subscribedEvents, arg)
					}
				}

			}
			eventstring := strings.Join(subscribedEvents, ",")
			log.Info().Str("events", eventstring).Str("jid", jid).Msg("Attempt to connect")
			killchannel.Create(txtid)
			go s.startClient(txtid, jid, token, subscribedEvents)
		}
	}
	err = rows.Err()
	if err != nil {
		log.Error().Err(err).Msg("DB Problem")
	}
}

func parseJID(arg string) (types.JID, bool) {
	if arg == "" {
		return types.JID{}, false
	}
	if arg[0] == '+' {
		arg = arg[1:]
	}
	if !strings.ContainsRune(arg, '@') {
		return types.NewJID(arg, types.DefaultUserServer), true
	} else {
		recipient, err := types.ParseJID(arg)
		if err != nil {
			log.Error().Err(err).Msg("Invalid JID")
			return recipient, false
		} else if recipient.User == "" {
			log.Error().Err(err).Msg("Invalid JID no server specified")
			return recipient, false
		}
		return recipient, true
	}
}

// getPlatformTypeEnum converts a platform type string to the corresponding DeviceProps enum
// Returns DESKTOP as default if the string doesn't match any known type
func getPlatformTypeEnum(platformType string) *waCompanionReg.DeviceProps_PlatformType {
	platformType = strings.ToUpper(strings.TrimSpace(platformType))

	switch platformType {
	case "UNKNOWN":
		return waCompanionReg.DeviceProps_UNKNOWN.Enum()
	case "CHROME":
		return waCompanionReg.DeviceProps_CHROME.Enum()
	case "FIREFOX":
		return waCompanionReg.DeviceProps_FIREFOX.Enum()
	case "IE":
		return waCompanionReg.DeviceProps_IE.Enum()
	case "OPERA":
		return waCompanionReg.DeviceProps_OPERA.Enum()
	case "SAFARI":
		return waCompanionReg.DeviceProps_SAFARI.Enum()
	case "EDGE":
		return waCompanionReg.DeviceProps_EDGE.Enum()
	case "DESKTOP":
		return waCompanionReg.DeviceProps_DESKTOP.Enum()
	case "IPAD":
		return waCompanionReg.DeviceProps_IPAD.Enum()
	case "ANDROID_TABLET":
		return waCompanionReg.DeviceProps_ANDROID_TABLET.Enum()
	case "OHANA":
		return waCompanionReg.DeviceProps_OHANA.Enum()
	case "ALOHA":
		return waCompanionReg.DeviceProps_ALOHA.Enum()
	case "CATALINA":
		return waCompanionReg.DeviceProps_CATALINA.Enum()
	case "TCL_TV":
		return waCompanionReg.DeviceProps_TCL_TV.Enum()
	case "IOS_PHONE":
		return waCompanionReg.DeviceProps_IOS_PHONE.Enum()
	case "IOS_CATALYST":
		return waCompanionReg.DeviceProps_IOS_CATALYST.Enum()
	case "ANDROID_PHONE":
		return waCompanionReg.DeviceProps_ANDROID_PHONE.Enum()
	case "ANDROID_AMBIGUOUS":
		return waCompanionReg.DeviceProps_ANDROID_AMBIGUOUS.Enum()
	case "WEAR_OS":
		return waCompanionReg.DeviceProps_WEAR_OS.Enum()
	case "AR_WRIST":
		return waCompanionReg.DeviceProps_AR_WRIST.Enum()
	case "AR_DEVICE":
		return waCompanionReg.DeviceProps_AR_DEVICE.Enum()
	case "UWP":
		return waCompanionReg.DeviceProps_UWP.Enum()
	case "VR":
		return waCompanionReg.DeviceProps_VR.Enum()
	default:
		log.Warn().Str("platformType", platformType).Msg("Unknown platform type, defaulting to DESKTOP")
		return waCompanionReg.DeviceProps_DESKTOP.Enum()
	}
}

func (s *server) startClient(userID string, textjid string, token string, subscriptions []string) {
	log.Info().Str("userid", userID).Str("jid", textjid).Msg("Starting websocket connection to Whatsapp")

	// Captura o canal desta sessão antes de qualquer retorno. O defer libera a
	// reserva mesmo em falhas de setup, evitando que /session/connect fique
	// permanentemente bloqueado por um canal órfão.
	kill := killchannel.Ensure(userID)
	defer deleteKillChannel(userID, kill)
	ctx, cancel := sessionContext(kill)
	defer cancel()

	resolvedWAVersion := ResolveWAVersion(ctx)
	log.Info().Str("userid", userID).Str("wa_version", resolvedWAVersion.String()).Msg("using WA version")

	// Connection retry constants
	const maxConnectionRetries = 3
	const connectionRetryBaseWait = 5 * time.Second

	// Resolve o device persistido a partir do vínculo salvo (device_jid/jid).
	// Nunca escolhe um device arbitrário quando há ambiguidade: nesse caso a
	// conexão é recusada para não trocar credenciais de outro usuário.
	deviceStore, err := s.resolveDeviceStore(ctx, userID)
	if err != nil {
		log.Error().Err(err).Str("user_id", userID).Msg("Cannot resolve session device; refusing to select another device")
		return
	}
	if deviceStore == nil {
		log.Warn().Str("user_id", userID).Msg("No store found. Creating new one")
		deviceStore = container.NewDevice()
	}

	clientLog := waLog.Stdout("Client", *waDebug, *colorOutput)

	// Create the client with initialized deviceStore
	var client *whatsmeow.Client
	if *waDebug != "" {
		client = whatsmeow.NewClient(deviceStore, clientLog)
	} else {
		client = whatsmeow.NewClient(deviceStore, nil)
	}

	// Now we can use the client with the manager
	clientManager.SetWhatsmeowClient(userID, client)

	store.DeviceProps.PlatformType = getPlatformTypeEnum(*platformType)
	store.DeviceProps.Os = osName

	mycli := MyClient{
		WAClient:         client,
		userID:           userID,
		token:            token,
		subscriptions:    subscriptions,
		db:               s.db,
		s:                s,
		appStateRecovery: newAppStateRecovery(userID, client),
	}
	mycli.WAClient.AddEventHandler(mycli.myEventHandler)

	// Store the MyClient in clientManager
	clientManager.SetMyClient(userID, &mycli)

	// Processa eventos fora da goroutine de dispatch do whatsmeow.
	mycli.startEventWorkers(ctx)

	// Recupera a sessão quando um SendMessage/SendChatPresence falha com
	// socket fechado. Antes o -socketrecovery existia mas nunca era ativado.
	if recovery := startSocketRecovery(ctx, cancel, userID, client); recovery != nil {
		defer clientManager.removeSocketRecovery(userID, recovery)
	}

	httpClient := resty.New()
	httpClient.SetRedirectPolicy(resty.FlexibleRedirectPolicy(15))
	if *waDebug == "DEBUG" {
		httpClient.SetDebug(true)
	}
	httpClient.SetTimeout(30 * time.Second)
	httpClient.SetTLSClientConfig(&tls.Config{InsecureSkipVerify: true})
	httpClient.OnError(func(req *resty.Request, err error) {
		if v, ok := err.(*resty.ResponseError); ok {
			// v.Response contains the last response from the server
			// v.Err contains the original error
			log.Debug().Str("response", v.Response.String()).Msg("resty error")
			log.Error().Err(v.Err).Msg("resty error")
		}
	})

	// Set proxy if defined in DB (assumes users table contains proxy_url column)
	var proxyURL string
	err = s.db.Get(&proxyURL, "SELECT proxy_url FROM users WHERE id=$1", userID)
	if err == nil && proxyURL != "" {
		parsed, perr := url.Parse(proxyURL)
		if perr != nil {
			log.Warn().Err(perr).Str("proxy", proxyURL).Msg("Invalid proxy URL, skipping proxy setup")
		} else {

			log.Info().Str("proxy", proxyURL).Msg("Configuring proxy")

			if parsed.Scheme == "socks5" || parsed.Scheme == "socks5h" {
				dialer, derr := proxy.FromURL(parsed, nil)
				if derr != nil {
					log.Warn().Err(derr).Str("proxy", proxyURL).Msg("Failed to build SOCKS proxy dialer, skipping proxy setup")
				} else {
					httpClient.SetProxy(proxyURL)
					client.SetSOCKSProxy(dialer, whatsmeow.SetProxyOptions{})
					log.Info().Msg("SOCKS proxy configured successfully")
				}
			} else {
				httpClient.SetProxy(proxyURL)
				client.SetProxyAddress(parsed.String(), whatsmeow.SetProxyOptions{})
				log.Info().Msg("HTTP/HTTPS proxy configured successfully")
			}
		}
	}
	clientManager.SetHTTPClient(userID, httpClient)

	// Encerra esta sessão sem apagar uma reconexão mais nova. Usado tanto em
	// retornos antecipados (falha de QR/connect) quanto no keep-alive.
	cleanupSession := func() {
		if !clientManager.DeleteWhatsmeowClientIf(userID, client) {
			return
		}
		client.Disconnect()
		if clientManager.GetMyClient(userID) == &mycli {
			clientManager.DeleteMyClient(userID)
		}
		if clientManager.GetHTTPClient(userID) == httpClient {
			clientManager.DeleteHTTPClient(userID)
		}
		if err := s.clearSessionQRCode(userID); err != nil {
			log.Error().Err(err).Msg("Failed to clear QR code on session shutdown")
		}
	}
	keepClient := false
	defer func() {
		if !keepClient {
			cleanupSession()
		}
	}()

	if client.Store.ID == nil {
		// No ID stored, new login
		qrChan, err := client.GetQRChannel(ctx)
		if err != nil {
			// This error means that we're already logged in, so ignore it.
			if !errors.Is(err, whatsmeow.ErrQRStoreContainsID) {
				log.Error().Err(err).Msg("Failed to get QR channel")
				return
			}
		} else {
			err = client.ConnectContext(ctx) // Must connect to generate QR code
			if err != nil {
				log.Error().Err(err).Msg("Failed to connect client")
				return
			}

			myuserinfo, found := userinfocache.Get(token)

		qrLoop:
			for {
				select {
				case <-ctx.Done():
					log.Info().Str("userid", userID).Msg("Session stopped while waiting for QR scan")
					break qrLoop
				case evt, ok := <-qrChan:
					if !ok {
						break qrLoop
					}
					switch evt.Event {
					case "code":
						// Display QR code in terminal (useful for testing/developing)
						if *logType != "json" {
							qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
							fmt.Println("QR code:\n", evt.Code)
						}
						// Store encoded/embeded base64 QR on database for retrieval with the /qr endpoint
						image, _ := qrcode.Encode(evt.Code, qrcode.Medium, 256)
						base64qrcode := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
						sqlStmt := `UPDATE users SET qrcode=$1 WHERE id=$2`
						_, err := s.db.Exec(sqlStmt, base64qrcode, userID)
						if err != nil {
							log.Error().Err(err).Msg(sqlStmt)
						} else {
							if found {
								v := updateUserInfo(myuserinfo, "Qrcode", base64qrcode)
								userinfocache.Set(token, v, cache.NoExpiration)
								log.Info().Str("qrcode", base64qrcode).Msg("update cache userinfo with qr code")
							}
						}

						//send QR code with webhook
						postmap := make(map[string]interface{})
						postmap["event"] = evt.Event
						postmap["qrCodeBase64"] = base64qrcode
						postmap["type"] = "QR"

						sendEventWithWebHook(&mycli, postmap, "")

					case "timeout":
						// Clear QR code from DB on timeout
						// Send webhook notifying QR timeout before cleanup
						postmap := make(map[string]interface{})
						postmap["event"] = evt.Event
						postmap["type"] = "QRTimeout"
						sendEventWithWebHook(&mycli, postmap, "")

						sqlStmt := `UPDATE users SET qrcode='' WHERE id=$1`
						_, err := s.db.Exec(sqlStmt, userID)
						if err != nil {
							log.Error().Err(err).Msg(sqlStmt)
						} else {
							if found {
								v := updateUserInfo(myuserinfo, "Qrcode", "")
								userinfocache.Set(token, v, cache.NoExpiration)
							}
						}
						log.Warn().Msg("QR timeout killing channel")
						// cancel() leva ao cleanupSession no keep-alive abaixo.
						cancel()
					case "success":
						log.Info().Msg("QR pairing ok!")
						// Clear QR code after pairing
						sqlStmt := `UPDATE users SET qrcode='', connected=1 WHERE id=$1`
						_, err := s.db.Exec(sqlStmt, userID)
						if err != nil {
							log.Error().Err(err).Msg(sqlStmt)
						} else {
							if found {
								v := updateUserInfo(myuserinfo, "Qrcode", "")
								userinfocache.Set(token, v, cache.NoExpiration)
							}
						}
						break qrLoop
					case "passkey-request":
						log.Warn().Str("userID", userID).Msg("WhatsApp is requiring passkey authentication for this account. Passkey pairing is not supported.")
						postmap := make(map[string]interface{})
						postmap["event"] = evt.Event
						postmap["type"] = "PasskeyRequest"
						postmap["error"] = "WhatsApp requires passkey authentication for this account, which is not supported."
						sendEventWithWebHook(&mycli, postmap, "")
					default:
						log.Info().Str("event", evt.Event).Msg("Login event")
					}
				}
			}
		}

	} else {
		// Already logged in, just connect
		log.Info().Msg("Already logged in, just connect")

		lastErr := connectSessionWithRetry(ctx, func() error { return client.ConnectContext(ctx) }, maxConnectionRetries, connectionRetryBaseWait)

		if lastErr != nil {
			log.Error().
				Err(lastErr).
				Str("userid", userID).
				Int("attempts", maxConnectionRetries).
				Msg("Failed to connect to WhatsApp after all retry attempts")

			// A limpeza do cliente/manager é feita pelo defer (cleanupSession),
			// que não apaga uma reconexão mais nova.
			sqlStmt := `UPDATE users SET qrcode='', connected=0 WHERE id=$1`
			_, dbErr := s.db.Exec(sqlStmt, userID)
			if dbErr != nil {
				log.Error().Err(dbErr).Msg("Failed to update user status after connection error")
			}

			// Use the existing mycli instance from outer scope
			postmap := make(map[string]interface{})
			postmap["event"] = "ConnectFailure"
			postmap["error"] = lastErr.Error()
			postmap["type"] = "ConnectFailure"
			postmap["attempts"] = maxConnectionRetries
			postmap["reason"] = "Failed to connect after retry attempts"
			sendEventWithWebHook(&mycli, postmap, "")

			return
		}
	}

	// Keep connected client live until disconnected/killed
	keepClient = true
	for {
		select {
		case <-ctx.Done():
			cleanupSession()
			return
		default:
			time.Sleep(1000 * time.Millisecond)
		}
	}
}

// myEventHandler apenas enfileira: o dispatch do whatsmeow não pode esperar
// marshal de payload, escrita no banco ou chunking de recibos.
func (mycli *MyClient) myEventHandler(rawEvt interface{}) {
	mycli.enqueueEvent(rawEvt)
}

func (mycli *MyClient) handleEvent(rawEvt interface{}) {
	txtid := mycli.userID
	postmap := make(map[string]interface{})
	postmap["event"] = rawEvt
	dowebhook := 0
	path := ""

	switch evt := rawEvt.(type) {
	case *events.AppStateSyncComplete:
		if mycli.appStateRecovery != nil {
			mycli.appStateRecovery.completed(evt)
		}
		if len(mycli.WAClient.Store.PushName) > 0 && evt.Name == appstate.WAPatchCriticalBlock {
			err := mycli.WAClient.SendPresence(context.Background(), automaticPresence)
			if err != nil {
				log.Warn().Err(err).Str("presence", string(automaticPresence)).Msg("Failed to send automatic presence")
			} else {
				log.Info().Str("presence", string(automaticPresence)).Msg("Set automatic presence")
			}
		}
	case *events.AppStateSyncError:
		if mycli.appStateRecovery == nil {
			log.Warn().Str("userID", mycli.userID).Str("collection", string(evt.Name)).Bool("fullSync", evt.FullSync).Err(evt.Error).Msg("App state sync failed")
			break
		}
		recovery, ctx := mycli.appStateRecovery, mycli.WAClient.BackgroundEventCtx
		safeGo("appstate-recovery", func() { recovery.handleError(ctx, evt, time.Now()) })
	case *events.Connected, *events.PushNameSetting:
		postmap["type"] = "Connected"
		dowebhook = 1
		if len(mycli.WAClient.Store.PushName) == 0 {
			break
		}
		err := mycli.WAClient.SendPresence(context.Background(), automaticPresence)
		if err != nil {
			log.Warn().Err(err).Str("presence", string(automaticPresence)).Msg("Failed to send automatic presence")
		} else {
			log.Info().Str("presence", string(automaticPresence)).Msg("Set automatic presence")
		}
		sqlStmt := `UPDATE users SET connected=1 WHERE id=$1`
		_, err = mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}
		if mycli.WAClient.Store != nil && mycli.WAClient.Store.ID != nil {
			connectedJID := mycli.WAClient.Store.ID.ToNonAD().String()
			deviceJID := mycli.WAClient.Store.ID.String()
			q := mycli.db.Rebind(`UPDATE users SET jid=?, device_jid=? WHERE id=?`)
			if _, err := mycli.db.Exec(q, connectedJID, deviceJID, mycli.userID); err != nil {
				log.Warn().Err(err).Str("user_id", mycli.userID).Msg("Failed to persist JID/device on connect")
			}
		}
	case *events.PairSuccess:
		log.Info().Str("userid", mycli.userID).Str("token", mycli.token).Str("ID", evt.ID.String()).Str("BusinessName", evt.BusinessName).Str("Platform", evt.Platform).Msg("QR Pair Success")
		jidStr := evt.ID.ToNonAD().String()
		deviceJID := evt.ID.String()
		if mycli.WAClient.Store != nil && mycli.WAClient.Store.ID != nil {
			jidStr = mycli.WAClient.Store.ID.ToNonAD().String()
			deviceJID = mycli.WAClient.Store.ID.String()
		}
		sqlStmt := mycli.db.Rebind(`UPDATE users SET jid=?, device_jid=? WHERE id=?`)
		_, err := mycli.db.Exec(sqlStmt, jidStr, deviceJID, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}

		postmap["type"] = "PairSuccess"
		dowebhook = 1

		myuserinfo, found := userinfocache.Get(mycli.token)
		if !found {
			log.Warn().Msg("No user info cached on pairing?")
		} else {
			txtid = myuserinfo.(Values).Get("Id")
			token := myuserinfo.(Values).Get("Token")
			v := updateUserInfo(myuserinfo, "Jid", jidStr)
			userinfocache.Set(token, v, cache.NoExpiration)
			log.Info().Str("jid", jidStr).Str("userid", txtid).Str("token", token).Msg("User information set")
		}

		// Check if automatic history sync is enabled and trigger it after QR code is scanned
		var daysToSyncHistory int
		query := "SELECT COALESCE(history, 0) FROM users WHERE id=$1"
		query = mycli.db.Rebind(query)
		err = mycli.db.Get(&daysToSyncHistory, query, mycli.userID)
		if err != nil {
			log.Warn().Err(err).Str("userID", mycli.userID).Msg("Failed to get history from database")
		} else if daysToSyncHistory > 0 {
			// Trigger history sync in a goroutine to avoid blocking
			// Wait a bit for the connection to be fully established
			go func() {
				time.Sleep(2 * time.Second) // Give WhatsApp time to fully establish connection

				log.Info().
					Str("userID", mycli.userID).
					Int("days", daysToSyncHistory).
					Msg("Triggering automatic history sync after QR code scan")

				// Use the SyncWhatsAppHistory logic but for a single user
				// Calculate message count based on days (estimate: 15 messages per day)
				count := daysToSyncHistory * 15
				if count > 500 {
					count = 500 // WhatsApp limit
				}
				if count < 50 {
					count = 50 // Minimum reasonable count
				}

				// Get chats from WhatsApp (contacts and groups)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()

				var chatJIDs []string

				// Get all contacts
				contacts, err := mycli.WAClient.Store.Contacts.GetAllContacts(ctx)
				if err != nil {
					log.Error().Err(err).Str("userID", mycli.userID).Msg("Failed to get contacts for history sync")
				} else {
					for jid := range contacts {
						chatJIDs = append(chatJIDs, jid.String())
					}
				}

				// Get all groups
				groups, err := mycli.WAClient.GetJoinedGroups(ctx)
				if err != nil {
					log.Error().Err(err).Str("userID", mycli.userID).Msg("Failed to get groups for history sync")
				} else {
					for _, group := range groups {
						chatJIDs = append(chatJIDs, group.JID.String())
					}
				}

				// Sync each chat with a small delay between requests
				for _, chatJIDStr := range chatJIDs {
					chatJID, err := types.ParseJID(chatJIDStr)
					if err != nil {
						log.Warn().Err(err).Str("chatJID", chatJIDStr).Msg("Failed to parse chat JID, skipping")
						continue
					}

					// Use the syncHistoryForChat function from handlers.go
					err = mycli.s.syncHistoryForChat(context.Background(), mycli.userID, chatJID, count)
					if err != nil {
						log.Warn().Err(err).Str("chatJID", chatJIDStr).Msg("Failed to sync history for chat")
					} else {
						log.Info().Str("chatJID", chatJIDStr).Int("count", count).Msg("History sync request sent for chat")
					}

					// Small delay between requests to avoid overwhelming WhatsApp
					time.Sleep(100 * time.Millisecond)
				}

				log.Info().
					Str("userID", mycli.userID).
					Int("days", daysToSyncHistory).
					Int("chatsSynced", len(chatJIDs)).
					Msg("Automatic history sync completed after QR code scan")
			}()
		}
	case *events.StreamReplaced:
		log.Info().Msg("Received StreamReplaced event")
		return
	case *events.Message:
		log.Info().
			Str("chat", evt.Info.Chat.String()).
			Str("sender", evt.Info.Sender.String()).
			Str("id", evt.Info.ID).
			Bool("isGroup", evt.Info.IsGroup).
			Bool("isFromMe", evt.Info.IsFromMe).
			Msg("RAW Message recebida")
		// Ignorar status/broadcast e newsletters: recovery só vale para mensagem normal (privado/grupo).
		chatStr := evt.Info.Chat.String()
		if strings.Contains(chatStr, "@newsletter") || evt.Info.Chat.Server == types.BroadcastServer || chatStr == "status@broadcast" {
			log.Debug().
				Str("chat", chatStr).
				Str("id", evt.Info.ID).
				Msg("Message ignorada (status/broadcast/newsletter, sem recovery)")
			return
		}

		lastMessageCache.Set(mycli.userID, &evt.Info, cache.DefaultExpiration)

		postmap["type"] = "Message"
		dowebhook = 1

		// Correlação com pedidos peer (manual via API ou auto-retry):
		// a cópia reenviada chega como Message normal com UnavailableRequestID.
		if evt.UnavailableRequestID != "" {
			postmap["unavailableRequestId"] = string(evt.UnavailableRequestID)
		}
		if evt.RetryCount > 0 {
			postmap["retryCount"] = evt.RetryCount
		}
		if evt.UnavailableRequestID != "" {
			markUnavailableRecovered(mycli.userID, evt.Info.ID, string(evt.UnavailableRequestID))
		} else {
			// Reenvio do remetente com o mesmo ID também resolve o pendente.
			markUnavailableRecovered(mycli.userID, evt.Info.ID, "")
		}
		metaParts := []string{fmt.Sprintf("pushname: %s", evt.Info.PushName), fmt.Sprintf("timestamp: %s", evt.Info.Timestamp)}
		if evt.Info.Type != "" {
			metaParts = append(metaParts, fmt.Sprintf("type: %s", evt.Info.Type))
		}
		if evt.Info.Category != "" {
			metaParts = append(metaParts, fmt.Sprintf("category: %s", evt.Info.Category))
		}
		if evt.IsViewOnce {
			metaParts = append(metaParts, "view once")
		}
		if evt.IsViewOnce {
			metaParts = append(metaParts, "ephemeral")
		}

		log.Info().Str("id", evt.Info.ID).Str("source", evt.Info.SourceString()).Str("parts", strings.Join(metaParts, ", ")).Msg("Message Received")

		// Mobile WhatsApp clients (since ~mid-2025) deliver edits, encrypted
		// reactions and poll edits wrapped in secretEncryptedMessage. Without
		// decryption the webhook only sees the ciphertext and downstream
		// consumers cannot read the edited text. whatsmeow's
		// DecryptSecretEncryptedMessage handles every step (HKDF from the
		// original message's secret + AES-GCM); we swap the decrypted body
		// in so the rest of this handler (and every downstream consumer)
		// sees the legacy protocolMessage shape, identical to a desktop edit.
		if encMessage := evt.Message.GetSecretEncryptedMessage(); encMessage != nil {
			decrypted, derr := mycli.WAClient.DecryptSecretEncryptedMessage(context.Background(), evt)
			if derr != nil {
				postmap["secretDecryptFailed"] = true
				postmap["secretEncType"] = encMessage.GetSecretEncType().String()
				log.Warn().
					Err(derr).
					Str("messageID", evt.Info.ID).
					Str("secretEncType", encMessage.GetSecretEncType().String()).
					Msg("DecryptSecretEncryptedMessage failed")
			} else if decrypted != nil {
				postmap["secretDecrypted"] = true
				log.Info().
					Str("messageID", evt.Info.ID).
					Str("secretEncType", encMessage.GetSecretEncType().String()).
					Msg("Decrypted secretEncryptedMessage; swapping evt.Message")
				evt.Message = decrypted
			}
		}

		// Mídia nunca é baixada no handler: o download bloqueante (até 10min)
		// travava a fila sequencial de eventos do whatsmeow e causava
		// atraso/perda de mensagens, principalmente em grupos com rajadas.
		// As chaves (url/directPath/mediaKey/...) seguem no payload do evento
		// e a mídia é obtida sob demanda via /chat/download/*.

		// Save message to history
		// Get user's history setting from cache
		var historyLimit int
		userinfo, found := userinfocache.Get(mycli.token)
		if found {
			historyStr := userinfo.(Values).Get("History")
			historyLimit, _ = strconv.Atoi(historyStr)
		} else {
			log.Warn().Str("userID", mycli.userID).Msg("User info not found in cache, skipping history")
			historyLimit = 0
		}

		if historyLimit > 0 {
			messageType := "text"
			textContent := ""
			mediaLink := ""
			caption := ""
			replyToMessageID := ""

			// Check for delete messages first
			if protocolMsg := evt.Message.GetProtocolMessage(); protocolMsg != nil && protocolMsg.GetType() == 0 {
				messageType = "delete"
				if protocolMsg.GetKey() != nil {
					textContent = protocolMsg.GetKey().GetID() // Store the deleted message ID
				}
				log.Info().Str("deletedMessageID", textContent).Str("messageID", evt.Info.ID).Msg("Delete message detected")
			} else if protocolMsg := evt.Message.GetProtocolMessage(); protocolMsg != nil && protocolMsg.GetType() == 14 {
				// Edição de mensagem (MESSAGE_EDIT): guarda o ID original e o novo texto
				messageType = "edited"
				if protocolMsg.GetKey() != nil {
					replyToMessageID = protocolMsg.GetKey().GetID()
				}
				if edited := protocolMsg.GetEditedMessage(); edited != nil {
					if conv := edited.GetConversation(); conv != "" {
						textContent = conv
					} else if ext := edited.GetExtendedTextMessage(); ext != nil {
						textContent = ext.GetText()
					}
				}
				log.Info().Str("editedMessageID", replyToMessageID).Str("messageID", evt.Info.ID).Msg("Edited message detected")
				// Check for reactions
			} else if reaction := evt.Message.GetReactionMessage(); reaction != nil {
				messageType = "reaction"
				replyToMessageID = reaction.GetKey().GetID()
				textContent = reaction.GetText() // This will be the emoji
			} else if img := evt.Message.GetImageMessage(); img != nil {
				messageType = "image"
				caption = img.GetCaption()
			} else if video := evt.Message.GetVideoMessage(); video != nil {
				messageType = "video"
				caption = video.GetCaption()
			} else if audio := evt.Message.GetAudioMessage(); audio != nil {
				messageType = "audio"
			} else if doc := evt.Message.GetDocumentMessage(); doc != nil {
				messageType = "document"
				caption = doc.GetCaption()
			} else if sticker := evt.Message.GetStickerMessage(); sticker != nil {
				messageType = "sticker"
			} else if contact := evt.Message.GetContactMessage(); contact != nil {
				messageType = "contact"
				textContent = contact.GetDisplayName()
			} else if location := evt.Message.GetLocationMessage(); location != nil {
				messageType = "location"
				textContent = location.GetName()
			} else if poll := evt.Message.GetPollCreationMessage(); poll != nil {
				messageType = "poll"
				textContent = poll.GetName()
			} else if vote := evt.Message.GetPollUpdateMessage(); vote != nil {
				// Voto de enquete: o voto em si é criptografado; guarda o ID da enquete
				messageType = "poll_vote"
				if vote.GetPollCreationMessageKey() != nil {
					replyToMessageID = vote.GetPollCreationMessageKey().GetID()
				}
			} else if btn := evt.Message.GetButtonsResponseMessage(); btn != nil {
				messageType = "button_response"
				textContent = btn.GetSelectedDisplayText()
				if textContent == "" {
					textContent = btn.GetSelectedButtonID()
				}
			} else if list := evt.Message.GetListResponseMessage(); list != nil {
				messageType = "list_response"
				textContent = list.GetTitle()
				if reply := list.GetSingleSelectReply(); reply != nil && reply.GetSelectedRowID() != "" {
					if textContent == "" {
						textContent = reply.GetSelectedRowID()
					} else {
						textContent = textContent + " [" + reply.GetSelectedRowID() + "]"
					}
				}
			} else if inter := evt.Message.GetInteractiveResponseMessage(); inter != nil {
				messageType = "interactive_response"
				textContent = inter.GetBody().GetText()
			}

			// Tipos com textContent próprio (não extrair de conversation/extended/caption)
			isClassifiedType := messageType == "reaction" || messageType == "delete" ||
				messageType == "edited" || messageType == "poll" || messageType == "poll_vote" ||
				messageType == "button_response" || messageType == "list_response" ||
				messageType == "interactive_response"

			// Extract text content for non-reaction and non-delete messages
			if !isClassifiedType {
				if conv := evt.Message.GetConversation(); conv != "" {
					textContent = conv
				} else if ext := evt.Message.GetExtendedTextMessage(); ext != nil {
					textContent = ext.GetText()
					// Check if this is a reply to another message
					if contextInfo := ext.GetContextInfo(); contextInfo != nil && contextInfo.GetStanzaID() != "" {
						replyToMessageID = contextInfo.GetStanzaID()
					}
				} else {
					textContent = caption
				}
			}

			// Set default text content when nothing was extracted (also for
			// classified types that arrived with empty display text)
			if textContent == "" {
				switch messageType {
				case "image":
					textContent = ":image:"
				case "video":
					textContent = ":video:"
				case "audio":
					textContent = ":audio:"
				case "document":
					textContent = ":document:"
				case "sticker":
					textContent = ":sticker:"
				case "contact":
					textContent = ":contact:"
				case "location":
					textContent = ":location:"
				case "poll":
					textContent = ":poll:"
				case "poll_vote":
					textContent = ":poll_vote:"
				case "button_response":
					textContent = ":button_response:"
				case "list_response":
					textContent = ":list_response:"
				case "interactive_response":
					textContent = ":interactive_response:"
				case "edited":
					textContent = ":edited:"
				}
			}

			// Check for replies in regular conversation messages too
			if messageType == "text" && replyToMessageID == "" {
				// For regular text messages, check if there's context info indicating a reply
				// This might be available in the message context
				if conv := evt.Message.GetConversation(); conv != "" {
					// Check if the message has reply context (this depends on WhatsApp message structure)
					// For now, we'll rely on ExtendedTextMessage for reply detection
				}
			}

			// Only save if there's meaningful content (including delete messages)
			if textContent != "" || mediaLink != "" || (messageType != "text" && messageType != "reaction") || messageType == "delete" {
				// Serializar evt para JSON
				evtJSON, err := json.Marshal(evt)
				if err != nil {
					log.Error().Err(err).Msg("Failed to marshal event to JSON")
					evtJSON = []byte("{}")
				}

				err = mycli.s.saveMessageToHistory(
					mycli.userID,
					evt.Info.Chat.String(),
					evt.Info.Sender.String(),
					evt.Info.ID,
					evt.Info.Timestamp,
					messageType,
					textContent,
					mediaLink,
					replyToMessageID,
					string(evtJSON),
				)

				if err != nil {
					log.Error().Err(err).
						Str("userID", mycli.userID).
						Str("chat", evt.Info.Chat.String()).
						Str("messageID", evt.Info.ID).
						Str("messageType", messageType).
						Msg("Failed to save message to history (webhook foi enviado sem history)")
				} else {
					// 🚀 NOVO: trim assíncrono com debounce
					mycli.s.scheduleTrim(
						mycli.userID,
						evt.Info.Chat.String(),
						historyLimit,
					)
				}
			} else {
				log.Debug().Str("messageType", messageType).Str("messageID", evt.Info.ID).Msg("Skipping empty message from history")
			}
		}

	case *events.Receipt:
		// Recibos de grupo são ignorados por padrão; -forwardgroupreceipts
		// permite encaminhá-los quando o consumidor precisa.
		if evt.IsGroup && (forwardGroupReceipts == nil || !*forwardGroupReceipts) {
			log.Debug().
				Strs("id", evt.MessageIDs).
				Str("source", evt.SourceString()).
				Str("chat", evt.Chat.String()).
				Msg("ReadReceipt de grupo ignorado")
			return
		}
		// Filtro opcional de IsFromMe (ZapFluxo ignora de qualquer forma).
		// Default false para não quebrar outros consumidores que usam ReadSelf.
		if webhookReceiptSkipFromMe != nil && *webhookReceiptSkipFromMe && evt.IsFromMe {
			log.Debug().
				Str("chat", evt.Chat.String()).
				Int("count", len(evt.MessageIDs)).
				Msg("ReadReceipt IsFromMe ignorado (receiptskipfromme)")
			return
		}

		var receiptState string
		if evt.Type == types.ReceiptTypeRead || evt.Type == types.ReceiptTypeReadSelf {
			log.Info().Strs("id", evt.MessageIDs).Str("source", evt.SourceString()).Str("timestamp", fmt.Sprintf("%v", evt.Timestamp)).Msg("Message was read")
			if evt.Type == types.ReceiptTypeRead {
				receiptState = "Read"
			} else {
				receiptState = "ReadSelf"
			}
		} else if evt.Type == types.ReceiptTypeDelivered {
			if len(evt.MessageIDs) > 0 {
				log.Info().Str("id", evt.MessageIDs[0]).Str("source", evt.SourceString()).Str("timestamp", fmt.Sprintf("%v", evt.Timestamp)).Msg("Message delivered")
			} else {
				log.Info().Str("source", evt.SourceString()).Msg("Message delivered (sem IDs)")
			}
			receiptState = "Delivered"
		} else {
			return
		}

		// Chunking: lotes grandes (ex: 30 IDs) travavam o receptor, que faz
		// update por ID antes do res 200 e estourava os 30s do resty.
		// Fatiar em N POSTs pequenos resolve sem aumentar timeout.
		if len(evt.MessageIDs) > receiptChunkSize() {
			sendReceiptChunks(mycli, postmap, evt, receiptState, receiptChunkSize())
			return
		}
		postmap["type"] = "ReadReceipt"
		postmap["state"] = receiptState
		dowebhook = 1
	case *events.Presence:
		postmap["type"] = "Presence"
		dowebhook = 1
		if evt.Unavailable {
			postmap["state"] = "offline"
			if evt.LastSeen.IsZero() {
				log.Info().Str("from", evt.From.String()).Msg("User is now offline")
			} else {
				log.Info().Str("from", evt.From.String()).Str("lastSeen", fmt.Sprintf("%v", evt.LastSeen)).Msg("User is now offline")
			}
		} else {
			postmap["state"] = "online"
			log.Info().Str("from", evt.From.String()).Msg("User is now online")
		}
	case *events.HistorySync:
		postmap["type"] = "HistorySync"
		// Envia o webhook antes do import: o consumidor não deve esperar o
		// processamento pesado, que roda no bulk worker (fora do dispatch).
		sendEventWithWebHook(mycli, postmap, path)
		dowebhook = 0

		if evt.Data != nil && evt.Data.Conversations != nil {
			func() {

				// Semáforo limita a 3 syncs concorrentes entre usuários. Roda no
				// bulk worker (nunca na thread do handler do whatsmeow).
				// Se a espera passar de 30s, algo está preso: loga WARN para
				// diagnóstico em vez de acumular em silêncio.
				waitStart := time.Now()
				historySyncSem <- struct{}{}
				if waited := time.Since(waitStart); waited > 30*time.Second {
					log.Warn().
						Str("userID", mycli.userID).
						Dur("waited", waited).
						Msg("HistorySync aguardou demais pelo semáforo (processamento preso?)")
				}
				defer func() { <-historySyncSem }()

				accountOwnerJID := ""
				if mycli.WAClient.Store != nil && mycli.WAClient.Store.ID != nil {
					accountOwnerJID = mycli.WAClient.Store.ID.ToNonAD().String()
				}

				var batch []HistoryMessage
				savedCount := 0

				for _, conv := range evt.Data.Conversations {
					if conv == nil || conv.ID == nil || conv.Messages == nil {
						continue
					}

					chatJID, err := types.ParseJID(*conv.ID)
					if err != nil {
						continue
					}

					for _, msg := range conv.Messages {
						if msg == nil || msg.Message == nil {
							continue
						}

						messageKey := msg.Message.GetKey()
						if messageKey == nil {
							continue
						}

						messageID := messageKey.GetID()
						if messageID == "" {
							continue
						}

						isFromMe := messageKey.GetFromMe()

						// =========================
						// senderJID
						// =========================
						var senderJID string
						var senderJIDForInfo types.JID

						if isFromMe {
							senderJID = accountOwnerJID
							if senderJID == "" {
								senderJID = "me"
							}
						} else {
							if chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer {
								senderJID = messageKey.GetParticipant()
							} else {
								senderJID = chatJID.String()
							}
						}

						if senderJID == "" {
							continue
						}

						// =========================
						// message
						// =========================
						message := msg.Message.GetMessage()
						if message == nil {
							continue
						}

						messageType := "unknown"
						textContent := ""
						mediaLink := ""
						quotedMessageID := ""

						if message.GetConversation() != "" {
							messageType = "text"
							textContent = message.GetConversation()

						} else if ext := message.GetExtendedTextMessage(); ext != nil {
							messageType = "text"
							textContent = ext.GetText()
							if ci := ext.GetContextInfo(); ci != nil {
								quotedMessageID = ci.GetStanzaID()
							}

						} else if img := message.GetImageMessage(); img != nil {
							messageType = "image"
							textContent = img.GetCaption()

						} else if vid := message.GetVideoMessage(); vid != nil {
							messageType = "video"
							textContent = vid.GetCaption()

						} else if audio := message.GetAudioMessage(); audio != nil {
							messageType = "audio"

						} else if doc := message.GetDocumentMessage(); doc != nil {
							messageType = "document"
							textContent = doc.GetCaption()

						} else if sticker := message.GetStickerMessage(); sticker != nil {
							messageType = "sticker"

						} else if contact := message.GetContactMessage(); contact != nil {
							messageType = "contact"
							textContent = contact.GetDisplayName()

						} else if location := message.GetLocationMessage(); location != nil {
							messageType = "location"
							textContent = location.GetName()

						} else if reaction := message.GetReactionMessage(); reaction != nil {
							messageType = "reaction"
							textContent = reaction.GetText()
							if reaction.GetKey() != nil {
								quotedMessageID = reaction.GetKey().GetID()
							}

						} else if protocolMsg := message.GetProtocolMessage(); protocolMsg != nil && protocolMsg.GetType() == 0 {
							messageType = "delete"
							if protocolMsg.GetKey() != nil {
								textContent = protocolMsg.GetKey().GetID()
							}

						} else if protocolMsg := message.GetProtocolMessage(); protocolMsg != nil && protocolMsg.GetType() == 14 {
							messageType = "edited"
							if protocolMsg.GetKey() != nil {
								quotedMessageID = protocolMsg.GetKey().GetID()
							}
							if edited := protocolMsg.GetEditedMessage(); edited != nil {
								if conv := edited.GetConversation(); conv != "" {
									textContent = conv
								} else if ext := edited.GetExtendedTextMessage(); ext != nil {
									textContent = ext.GetText()
								}
							}

						} else if poll := message.GetPollCreationMessage(); poll != nil {
							messageType = "poll"
							textContent = poll.GetName()

						} else if vote := message.GetPollUpdateMessage(); vote != nil {
							messageType = "poll_vote"
							if vote.GetPollCreationMessageKey() != nil {
								quotedMessageID = vote.GetPollCreationMessageKey().GetID()
							}

						} else if btn := message.GetButtonsResponseMessage(); btn != nil {
							messageType = "button_response"
							textContent = btn.GetSelectedDisplayText()
							if textContent == "" {
								textContent = btn.GetSelectedButtonID()
							}

						} else if list := message.GetListResponseMessage(); list != nil {
							messageType = "list_response"
							textContent = list.GetTitle()
							if reply := list.GetSingleSelectReply(); reply != nil && reply.GetSelectedRowID() != "" {
								if textContent == "" {
									textContent = reply.GetSelectedRowID()
								} else {
									textContent = textContent + " [" + reply.GetSelectedRowID() + "]"
								}
							}

						} else if inter := message.GetInteractiveResponseMessage(); inter != nil {
							messageType = "interactive_response"
							textContent = inter.GetBody().GetText()
						}

						if textContent == "" && messageType != "text" {
							textContent = ":" + messageType + ":"
						}

						// =========================
						// timestamp
						// =========================
						msgTimestamp := time.Now()
						if ts := msg.Message.GetMessageTimestamp(); ts > 0 {
							msgTimestamp = time.Unix(int64(ts), 0)
						}

						// =========================
						// senderJIDForInfo (CORRETO)
						// =========================
						if isFromMe {
							if accountOwnerJID != "" {
								senderJIDForInfo, _ = types.ParseJID(accountOwnerJID)
							}
						} else {
							if chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer {
								if messageKey.GetParticipant() != "" {
									senderJIDForInfo, _ = types.ParseJID(messageKey.GetParticipant())
								}
							} else {
								senderJIDForInfo = chatJID
							}
						}

						// =========================
						// messageInfo (🔥 AGORA FUNCIONA)
						// =========================
						messageInfo := types.MessageInfo{
							MessageSource: types.MessageSource{
								Chat:     chatJID,
								Sender:   senderJIDForInfo,
								IsFromMe: isFromMe,
								IsGroup:  chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer,
							},
							ID:        messageID,
							Timestamp: msgTimestamp,
							Type:      messageType,
						}

						// =========================
						// DATAJSON (FORMATO ANTIGO)
						// =========================
						messageEvent := map[string]interface{}{
							"Info":                  messageInfo,
							"Message":               message,
							"IsEphemeral":           false,
							"IsViewOnce":            false,
							"IsViewOnceV2":          false,
							"IsViewOnceV2Extension": false,
							"IsDocumentWithCaption": false,
							"IsLottieSticker":       false,
							"IsBotInvoke":           false,
							"IsEdit":                false,
							"SourceWebMsg":          nil,
							"UnavailableRequestID":  "",
							"RetryCount":            0,
							"NewsletterMeta":        nil,
							"RawMessage":            msg.Message,
						}

						evtJSON, err := json.Marshal(messageEvent)
						if err != nil {
							evtJSON = []byte("{}")
						}

						// =========================
						// SAVE
						// =========================
						if textContent != "" || messageType != "text" {

							batch = append(batch, HistoryMessage{
								UserID:          mycli.userID,
								ChatJID:         chatJID.String(),
								SenderJID:       senderJID,
								MessageID:       messageID,
								Timestamp:       msgTimestamp,
								MessageType:     messageType,
								TextContent:     textContent,
								MediaLink:       mediaLink,
								QuotedMessageID: quotedMessageID,
								DataJson:        string(evtJSON),
							})

							savedCount++
						}
					}
				}

				// =========================
				// BATCH INSERT
				// =========================
				if len(batch) > 0 {
					const batchSize = 500

					for i := 0; i < len(batch); i += batchSize {
						end := i + batchSize
						if end > len(batch) {
							end = len(batch)
						}

						err := mycli.s.batchSaveHistoryMessages(batch[i:end])
						if err != nil {
							log.Error().Err(err).Msg("batch insert error")
						}
					}
				}

				if savedCount > 0 {
					log.Info().
						Str("userID", mycli.userID).
						Int("savedCount", savedCount).
						Msg("HistorySync saved (fixed)")
				}
			}()
		}

	case *events.AppState:
		log.Info().Str("index", fmt.Sprintf("%+v", evt.Index)).Str("actionValue", fmt.Sprintf("%+v", evt.SyncActionValue)).Msg("App state event received")
	case *events.LoggedOut:
		postmap["type"] = "LoggedOut"
		dowebhook = 1
		log.Info().Str("reason", evt.Reason.String()).Msg("Logged out")
		defer func() {
			// Use a non-blocking send to prevent a deadlock if the receiver has already terminated.
			killchannel.Send(mycli.userID)
		}()
		sqlStmt := `UPDATE users SET connected=0 WHERE id=$1`
		_, err := mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := mycli.s.deleteSessionDevice(cleanupCtx, mycli.userID); err != nil {
			log.Error().Err(err).Str("user_id", mycli.userID).Msg("Failed to remove logged-out device store")
		} else if _, err := mycli.db.Exec(mycli.db.Rebind(`UPDATE users SET device_jid='' WHERE id=?`), mycli.userID); err != nil {
			log.Warn().Err(err).Str("user_id", mycli.userID).Msg("Failed to clear device_jid after logout")
		}
		cleanupCancel()
	case *events.ChatPresence:
		postmap["type"] = "ChatPresence"
		dowebhook = 1
		log.Info().Str("state", fmt.Sprintf("%s", evt.State)).Str("media", fmt.Sprintf("%s", evt.Media)).Str("chat", evt.MessageSource.Chat.String()).Str("sender", evt.MessageSource.Sender.String()).Msg("Chat Presence received")
	case *events.CallOffer:
		postmap["type"] = "CallOffer"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer")
	case *events.CallAccept:
		postmap["type"] = "CallAccept"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call accept")
	case *events.CallTerminate:
		postmap["type"] = "CallTerminate"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call terminate")
	case *events.CallOfferNotice:
		postmap["type"] = "CallOfferNotice"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer notice")
	case *events.CallRelayLatency:
		postmap["type"] = "CallRelayLatency"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call relay latency")
	case *events.Disconnected:
		postmap["type"] = "Disconnected"
		dowebhook = 1
		log.Info().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Disconnected from Whatsapp")
	case *events.ConnectFailure:
		postmap["type"] = "ConnectFailure"
		dowebhook = 1
		log.Error().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Failed to connect to Whatsapp")
	case *events.UndecryptableMessage:
		// status@broadcast (Status/Stories) não é usado: sem webhook e sem retry.
		if evt.Info.Chat.Server == types.BroadcastServer || evt.Info.Chat.String() == "status@broadcast" {
			log.Debug().
				Str("userID", mycli.userID).
				Str("messageID", string(evt.Info.ID)).
				Str("chat", evt.Info.Chat.String()).
				Str("sender", evt.Info.Sender.String()).
				Msg("UndecryptableMessage ignorada (status@broadcast)")
			return
		}
		postmap["type"] = "UndecryptableMessage"
		dowebhook = 1
		// Campos top-level para que o consumidor consiga chamar
		// /chat/request-unavailable-message sem parsear o evento bruto.
		postmap["chat"] = evt.Info.Chat.String()
		postmap["sender"] = evt.Info.Sender.String()
		postmap["messageId"] = evt.Info.ID
		postmap["timestamp"] = evt.Info.Timestamp.Unix()
		postmap["isFromMe"] = evt.Info.IsFromMe
		postmap["isGroup"] = evt.Info.IsGroup
		postmap["isUnavailable"] = evt.IsUnavailable
		postmap["unavailableType"] = string(evt.UnavailableType)
		postmap["decryptFailMode"] = string(evt.DecryptFailMode)
		log.Warn().
			Str("userID", mycli.userID).
			Str("info", evt.Info.SourceString()).
			Str("messageID", string(evt.Info.ID)).
			Str("chat", evt.Info.Chat.String()).
			Str("sender", evt.Info.Sender.String()).
			Bool("isGroup", evt.Info.IsGroup).
			Bool("isFromMe", evt.Info.IsFromMe).
			Bool("isUnavailable", evt.IsUnavailable).
			Str("unavailableType", string(evt.UnavailableType)).
			Str("decryptFailMode", string(evt.DecryptFailMode)).
			Str("msgType", evt.Info.Type).
			Time("msgTimestamp", evt.Info.Timestamp).
			Msg("Undecryptable message received, scheduling peer auto-retry")
		scheduleUnavailableAutoRetry(mycli, evt)
	case *events.MediaRetry:
		postmap["type"] = "MediaRetry"
		dowebhook = 1
		log.Info().Str("messageID", evt.MessageID).Msg("Media retry event")
	case *events.GroupInfo:
		postmap["type"] = "GroupInfo"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Group info updated")
		mediaCache.InvalidateGroupCache(evt.JID)
	case *events.JoinedGroup:
		postmap["type"] = "JoinedGroup"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Joined group")
		mediaCache.InvalidateGroupCache(evt.JID)
	case *events.Picture:
		postmap["type"] = "Picture"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Picture updated")
	case *events.BlocklistChange:
		postmap["type"] = "BlocklistChange"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Blocklist changed")
	case *events.Blocklist:
		postmap["type"] = "Blocklist"
		dowebhook = 1
		log.Info().Msg("Blocklist received")
	case *events.KeepAliveRestored:
		postmap["type"] = "KeepAliveRestored"
		dowebhook = 1
		log.Info().Msg("Keep alive restored")
	case *events.KeepAliveTimeout:
		postmap["type"] = "KeepAliveTimeout"
		dowebhook = 1
		log.Warn().Msg("Keep alive timeout")
	case *events.ClientOutdated:
		postmap["type"] = "ClientOutdated"
		dowebhook = 1
		log.Warn().Msg("Client outdated")
	case *events.TemporaryBan:
		postmap["type"] = "TemporaryBan"
		dowebhook = 1
		log.Info().Msg("Temporary ban")
	case *events.StreamError:
		postmap["type"] = "StreamError"
		dowebhook = 1
		log.Error().Str("code", evt.Code).Msg("Stream error")
	case *events.PairError:
		postmap["type"] = "PairError"
		dowebhook = 1
		log.Error().Msg("Pair error")
	case *events.PrivacySettings:
		postmap["type"] = "PrivacySettings"
		dowebhook = 1
		log.Info().Msg("Privacy settings updated")
	case *events.UserAbout:
		postmap["type"] = "UserAbout"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("User about updated")
	case *events.OfflineSyncCompleted:
		postmap["type"] = "OfflineSyncCompleted"
		dowebhook = 1
		log.Info().Msg("Offline sync completed")
	case *events.OfflineSyncPreview:
		postmap["type"] = "OfflineSyncPreview"
		dowebhook = 1
		log.Info().Msg("Offline sync preview")
	case *events.IdentityChange:
		postmap["type"] = "IdentityChange"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Identity changed")
	case *events.NewsletterJoin:
		postmap["type"] = "NewsletterJoin"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter joined")
	case *events.NewsletterLeave:
		postmap["type"] = "NewsletterLeave"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter left")
	case *events.NewsletterMuteChange:
		postmap["type"] = "NewsletterMuteChange"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter mute changed")
	case *events.NewsletterLiveUpdate:
		postmap["type"] = "NewsletterLiveUpdate"
		dowebhook = 1
		log.Info().Msg("Newsletter live update")
	case *events.FBMessage:
		postmap["type"] = "FBMessage"
		dowebhook = 1
		log.Info().Str("info", evt.Info.SourceString()).Msg("Facebook message received")
	default:
		log.Debug().
			Str("type", fmt.Sprintf("%T", evt)).
			Str("event", fmt.Sprintf("%+v", evt)).
			Msg("Unhandled event")
	}

	if dowebhook == 1 {
		sendEventWithWebHook(mycli, postmap, path)
	}
}
