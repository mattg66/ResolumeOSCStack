package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	dialTimeout      = 5 * time.Second
	reconnectMin     = 1 * time.Second
	reconnectMax     = 10 * time.Second
	pingInterval     = 5 * time.Second
	readTimeout      = 3 * pingInterval // no traffic or pong for this long means the link is dead
	writeTimeout     = 5 * time.Second
	outgoingCapacity = 64
)

type WSClient struct {
	conn      *websocket.Conn
	incoming  chan []byte
	outgoing  chan []byte
	done      chan struct{} // closed once the connection is finished, for any reason
	closeOnce sync.Once
}

func ResolumeWS(config Config) (*WSClient, error) {
	resolumeAddress := config.Resolume.IP + ":" + fmt.Sprintf("%d", config.Resolume.WebsocketPort)
	u := url.URL{Scheme: "ws", Host: resolumeAddress, Path: "/api/v1"}
	log.Printf("Connecting to Resolume Arena %s", u.String())

	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: dialTimeout,
	}
	c, _, err := dialer.Dial(u.String(), nil)
	if err != nil {
		return nil, err
	}
	log.Printf("Connected to Resolume Arena %s", u.String())

	client := &WSClient{
		conn:     c,
		incoming: make(chan []byte, 10),
		outgoing: make(chan []byte, outgoingCapacity),
		done:     make(chan struct{}),
	}

	c.SetReadDeadline(time.Now().Add(readTimeout))
	c.SetPongHandler(func(string) error {
		return c.SetReadDeadline(time.Now().Add(readTimeout))
	})

	go client.readPump()
	go client.writePump()

	return client, nil
}

func (ws *WSClient) readPump() {
	defer close(ws.incoming)
	defer ws.Close()
	for {
		_, message, err := ws.conn.ReadMessage()
		if err != nil {
			log.Printf("Resolume connection lost: %v", err)
			return
		}
		ws.conn.SetReadDeadline(time.Now().Add(readTimeout))
		select {
		case ws.incoming <- message:
		case <-ws.done:
			return
		}
	}
}

func (ws *WSClient) writePump() {
	defer ws.Close()
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case msg := <-ws.outgoing:
			ws.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := ws.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				log.Printf("Resolume write failed: %v", err)
				return
			}
		case <-ticker.C:
			if err := ws.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeTimeout)); err != nil {
				log.Printf("Resolume ping failed: %v", err)
				return
			}
		case <-ws.done:
			return
		}
	}
}

// Send queues a message for Resolume, waiting for room in the queue if a burst
// (such as subscribing to every clip on a new composition) has filled it. It
// returns false only if the connection has ended; it cannot block forever,
// because the write deadline and ping keepalive close a dead connection.
func (ws *WSClient) Send(msg []byte) bool {
	select {
	case <-ws.done:
		return false
	default:
	}
	select {
	case ws.outgoing <- msg:
		return true
	case <-ws.done:
		return false
	}
}

func (ws *WSClient) Messages() <-chan []byte {
	return ws.incoming
}

// Done is closed when the connection has ended.
func (ws *WSClient) Done() <-chan struct{} {
	return ws.done
}

// Close ends the connection. It is safe to call more than once and from any goroutine.
func (ws *WSClient) Close() {
	ws.closeOnce.Do(func() {
		close(ws.done)
		ws.conn.Close()
	})
}

// ParamUpdate is a subscribed parameter value pushed by Resolume.
type ParamUpdate struct {
	Type  string      `json:"type"`
	ID    int64       `json:"id"`
	Path  string      `json:"path"`
	Value interface{} `json:"value"`
}

// paramID returns the parameter ID from either an explicit id or a /parameter/by-id/N path.
func (u ParamUpdate) paramID() int64 {
	if u.ID != 0 {
		return u.ID
	}
	var id int64
	if _, err := fmt.Sscanf(u.Path, "/parameter/by-id/%d", &id); err == nil {
		return id
	}
	return 0
}

func subscribe(sc *safeClient, id int64) {
	subscribeData, err := json.Marshal(WSAction{
		Action:    "subscribe",
		Parameter: fmt.Sprintf("/parameter/by-id/%d", id),
	})
	if err != nil {
		return
	}
	sc.Send(subscribeData)
}

// runResolume keeps a connection to Resolume open for the life of the program,
// retrying with backoff whenever the connection cannot be made or is lost.
func runResolume(config Config, sc *safeClient, runningConfig *safeConfig, blackout *BlackoutMonitor) {
	delay := reconnectMin
	for {
		client, err := ResolumeWS(config)
		if err != nil {
			log.Printf("Could not connect to Resolume: %v (retrying in %s)", err, delay)
			time.Sleep(delay)
			delay = min(delay*2, reconnectMax)
			continue
		}
		delay = reconnectMin

		sc.set(client)
		handleMessages(client, sc, runningConfig, blackout)
		sc.set(nil)
		client.Close()

		log.Printf("Disconnected from Resolume, reconnecting in %s", delay)
		time.Sleep(delay)
	}
}

// handleMessages processes messages from Resolume until the connection ends.
func handleMessages(client *WSClient, sc *safeClient, runningConfig *safeConfig, blackout *BlackoutMonitor) {
	for msg := range client.Messages() {
		var receivedConfig CompositionConfig
		if err := json.Unmarshal(msg, &receivedConfig); err == nil && receivedConfig.Name.Value != "" {
			runningConfig.set(&receivedConfig)
			log.Printf("Composition: %s (%d layers, %d columns)", receivedConfig.Name.Value, len(receivedConfig.Layers), len(receivedConfig.Columns))

			for _, col := range receivedConfig.Columns {
				subscribe(sc, col.Name.ID)
			}
			for _, id := range blackout.SetComposition(&receivedConfig) {
				subscribe(sc, id)
			}
			continue
		}

		var update ParamUpdate
		if err := json.Unmarshal(msg, &update); err == nil && update.paramID() != 0 {
			blackout.ClipUpdate(update.paramID(), update.Value)
			continue
		}
	}
}
