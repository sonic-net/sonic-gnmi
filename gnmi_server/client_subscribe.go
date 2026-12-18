package gnmi

import (
	"fmt"
	"github.com/Workiva/go-datastructures/queue"
	log "github.com/golang/glog"
	"github.com/golang/protobuf/proto"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	sdc "github.com/sonic-net/sonic-gnmi/sonic_data_client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// ClientKey is the key used in the server's client map for duplicate detection.
// When EnableStreamMultiplexing is true, each stream gets a unique StreamID
// so multiple streams from the same peer coexist. When false, StreamID is 0
// and the peer address alone identifies the client (legacy behavior).
type ClientKey struct {
	PeerAddr string
	StreamID uint64
}

// Client contains information about a subscribe client that has connected to the server.
type Client struct {
	addr                     net.Addr
	id                       uint64 // Unique ID for this client instance
	enableStreamMultiplexing bool   // When true, include unique stream ID in Key() for multiplexing
	sendMsg                  atomic.Int64
	recvMsg                  atomic.Int64
	errors                   atomic.Int64
	polled                   chan struct{}
	pollStop                 chan struct{}
	pollSenders              sync.WaitGroup
	stop                     chan struct{}
	once                     chan struct{}
	mu                       sync.RWMutex
	closed                   bool
	q                        *queue.PriorityQueue
	subscribe                *gnmipb.SubscriptionList
	checkPathAccess          pathAccess
	// Wait for all sub go routine to finish
	w        sync.WaitGroup
	fatal    bool
	logLevel int
}

// Syslog level for error
const logLevelError int = 3
const logLevelDebug int = 7
const logLevelMax int = logLevelDebug

// subscribeReauthInterval bounds the lifetime of an established stream after
// its credentials or authorization are revoked.
const subscribeReauthInterval = time.Minute

var connectionManager *ConnectionManager
var connectionManagerMu sync.Mutex // Protects connectionManager initialization

// Global counter for unique client IDs
var clientIDCounter uint64

type pathCheckedStream struct {
	gnmipb.GNMI_SubscribeServer
	check func() error
}

type pathAccessError struct{ error }

func (s pathCheckedStream) Send(response *gnmipb.SubscribeResponse) error {
	if err := s.check(); err != nil {
		return pathAccessError{err}
	}
	return s.GNMI_SubscribeServer.Send(response)
}

// NewClient returns a new initialized client.
func NewClient(addr net.Addr) *Client {
	pq := queue.NewPriorityQueue(1, false)
	return &Client{
		addr:     addr,
		id:       atomic.AddUint64(&clientIDCounter, 1),
		q:        pq,
		logLevel: logLevelError,
	}
}

func (c *Client) setLogLevel(lvl int) {
	c.logLevel = lvl
}

func (c *Client) setConnectionManager(threshold int) {
	connectionManagerMu.Lock()
	defer connectionManagerMu.Unlock()

	if connectionManager != nil && threshold == connectionManager.GetThreshold() {
		return
	}
	connectionManager = &ConnectionManager{
		connections: make(map[string]struct{}),
		threshold:   threshold,
	}
	connectionManager.PrepareRedis()
}

// Key returns the client's key for use in the server's client map.
// When EnableStreamMultiplexing is true, each stream has a unique StreamID.
// When false, StreamID is 0 so all streams from the same peer share the same key (legacy behavior).
func (c *Client) Key() ClientKey {
	var streamID uint64
	if c.enableStreamMultiplexing {
		streamID = c.id
	}
	return ClientKey{PeerAddr: c.addr.String(), StreamID: streamID}
}

// String returns a human-readable description of the client for logging.
func (c *Client) String() string {
	return fmt.Sprintf("%s#%d", c.addr.String(), c.id)
}

// Populate SONiC data path from prefix and subscription path.
func (c *Client) populateDbPathSubscrition(sublist *gnmipb.SubscriptionList) ([]*gnmipb.Path, error) {
	var paths []*gnmipb.Path

	prefix := sublist.GetPrefix()
	log.V(6).Infof("prefix : %#v SubscribRequest : %#v", prefix, sublist)

	subscriptions := sublist.GetSubscription()
	if subscriptions == nil {
		return nil, fmt.Errorf("No Subscription")
	}

	for _, subscription := range subscriptions {
		path := subscription.GetPath()
		paths = append(paths, path)
	}

	log.V(6).Infof("gnmi Paths : %v", paths)
	return paths, nil
}

// Run starts the subscribe client. The first message received must be a
// SubscriptionList. Once the client is started, it will run until the stream
// is closed or the schedule completes. For Poll queries the Run will block
// internally after sync until a Poll request is made to the server.
func (c *Client) Run(stream gnmipb.GNMI_SubscribeServer, config *Config) (err error) {
	defer log.V(1).Infof("Client %s shutdown", c)
	ctx := stream.Context()
	var connectionKey string
	var valid bool

	if stream == nil {
		return grpc.Errorf(codes.FailedPrecondition, "cannot start client: stream is nil")
	}

	defer func() {
		if err != nil {
			c.errors.Add(1)
		}
	}()

	query, err := stream.Recv()
	c.recvMsg.Add(1)
	if err != nil {
		if err == io.EOF {
			return grpc.Errorf(codes.Aborted, "stream EOF received before init")
		}
		return grpc.Errorf(grpc.Code(err), "received error from client")
	}

	log.V(2).Infof("Client %s recieved initial query %v", c, query)

	c.subscribe = query.GetSubscribe()
	extensions := query.GetExtension()

	if c.subscribe == nil {
		return grpc.Errorf(codes.InvalidArgument, "first message must be SubscriptionList: %q", query)
	}

	prefix := c.subscribe.GetPrefix()
	origin := prefix.GetOrigin()
	target := prefix.GetTarget()

	paths, err := c.populateDbPathSubscrition(c.subscribe)
	if err != nil {
		return grpc.Errorf(codes.NotFound, "Invalid subscription path: %v %q", err, query)
	}
	checkPaths := func() error { return nil }
	if c.checkPathAccess != nil {
		rpcCtx := ctx
		var policyPrefix *gnmipb.Path
		if prefix != nil {
			policyPrefix = proto.Clone(prefix).(*gnmipb.Path)
		}
		policyPaths := make([]*gnmipb.Path, len(paths))
		for i, path := range paths {
			if path != nil {
				policyPaths[i] = proto.Clone(path).(*gnmipb.Path)
			}
		}
		checkPaths = func() error { return c.checkPathAccess(rpcCtx, policyPrefix, policyPaths, pathz.Mode_MODE_READ) }
		if err := checkPaths(); err != nil {
			return err
		}
		stream = pathCheckedStream{stream, checkPaths}
	}

	if o, err := ParseOrigin(paths); err != nil {
		return err // origin conflict within paths
	} else if len(origin) == 0 {
		origin = o // Use origin from paths if not given in prefix
	} else if len(o) != 0 && o != origin {
		return status.Error(codes.InvalidArgument, "Origin conflict between prefix and paths")
	}

	if connectionKey, valid = connectionManager.Add(c.addr, query.String()); !valid {
		return grpc.Errorf(codes.Unavailable, "Server connections are at capacity.")
	}

	defer connectionManager.Remove(connectionKey) // remove key from connection list

	var dc sdc.Client

	mode := c.subscribe.GetMode()

	log.V(3).Infof("mode=%v, origin=%q, target=%q", mode, origin, target)

	authTarget := "gnmi"
	if origin == "openconfig" {
		dc, err = sdc.NewTranslClient(prefix, paths, ctx, extensions, sdc.TranslWildcardOption{})
	} else if IsNativeOrigin(origin) {
		var targetDbName string
		dc, err = sdc.NewMixedDbClient(paths, prefix, origin, gnmipb.Encoding_JSON_IETF, "", "", &targetDbName)
		authTarget = "gnmi_" + targetDbName
	} else if len(origin) != 0 {
		return grpc.Errorf(codes.Unimplemented, "Unsupported origin: %s", origin)
	} else if target == "" {
		// No origin and no target: per gNMI spec section 2.7.1 an unset origin
		// defaults to "openconfig", which is also what Get does for this case.
		dc, err = sdc.NewTranslClient(prefix, paths, ctx, extensions, sdc.TranslWildcardOption{})
	} else if target == "OTHERS" {
		// This and subsequent conditions keep the legacy target based path
		// identification when origin == "" for backward compatibility.
		dc, err = sdc.NewNonDbClient(paths, prefix)
		authTarget = "gnmi_others"
	} else if target == "SHOW" {
		return grpc.Errorf(codes.Unimplemented, "SHOW does not support subscribe operations")
	} else if (target == "EVENTS") && (mode == gnmipb.SubscriptionList_STREAM) {
		dc, err = sdc.NewEventClient(paths, prefix, c.logLevel)
		authTarget = "gnmi_events"
	} else if targetDbName, ok, _, _ := sdc.IsTargetDb(target); ok {
		dc, err = sdc.NewDbClient(paths, prefix)
		authTarget = "gnmi_" + targetDbName
	} else {
		/* For any other target or no target create new Transl Client. */
		dc, err = sdc.NewTranslClient(prefix, paths, ctx, extensions, sdc.TranslWildcardOption{})
	}

	if err != nil {
		return grpc.Errorf(codes.NotFound, "%v", err)
	}

	defer dc.Close()
	ctx = stream.Context()
	ctx, err = authenticate(config, ctx, authTarget, false)
	if err != nil {
		return err
	}

	// Checked after authenticate so unauthenticated callers get
	// Unauthenticated instead of a policy result.
	if err := checkPathsBlacklist(config.PathsBlacklist, prefix, paths); err != nil {
		return err
	}

	switch mode {
	case gnmipb.SubscriptionList_STREAM:
		c.stop = make(chan struct{}, 1)
		c.w.Add(1)
		go dc.StreamRun(c.q, c.stop, &c.w, c.subscribe)
	case gnmipb.SubscriptionList_POLL:
		c.polled = make(chan struct{}, 1)
		c.pollStop = make(chan struct{})
		c.polled <- struct{}{}
		c.w.Add(1)
		go dc.PollRun(c.q, c.polled, &c.w, c.subscribe)
	case gnmipb.SubscriptionList_ONCE:
		c.once = make(chan struct{}, 1)
		c.once <- struct{}{}
		c.w.Add(1)
		go dc.OnceRun(c.q, c.once, &c.w, c.subscribe)
	default:
		return grpc.Errorf(codes.InvalidArgument, "Unkown subscription mode: %q", query)
	}

	log.V(1).Infof("Client %s running", c)
	reauthStop := make(chan struct{})
	reauthErr := make(chan error, 1)
	go monitorAuthentication(stream.Context(), subscribeReauthInterval, func() error {
		if _, err := authenticate(config, stream.Context(), authTarget, false); err != nil {
			return err
		}
		return checkPaths()
	}, c.Close, reauthStop, reauthErr)
	go c.recv(stream)
	err = c.send(stream, dc)
	close(reauthStop)
	c.Close()
	// Wait until all child go routines exited
	c.w.Wait()
	select {
	case err = <-reauthErr:
		return err
	default:
	}
	if err != nil {
		if policyErr, ok := err.(pathAccessError); ok {
			return policyErr.error
		}
		return grpc.Errorf(codes.InvalidArgument, "%s", err)
	}
	return nil
}

// Closing of client queue is triggered upon end of stream receive or stream error
// or fatal error of any client go routine .
// it will cause cancle of client context and exit of the send goroutines.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	log.V(1).Infof("Client %s Close, sendMsg %v recvMsg %v errors %v", c,
		c.sendMsg.Load(), c.recvMsg.Load(), c.errors.Load())
	if c.closed {
		return
	}
	c.closed = true
	if c.q != nil {
		if !c.q.Disposed() {
			c.q.Dispose()
		}
	}
	if c.stop != nil {
		close(c.stop)
	}
	if c.pollStop != nil {
		close(c.pollStop)
		c.pollSenders.Wait()
	}
	if c.polled != nil {
		close(c.polled)
	}
	if c.once != nil {
		close(c.once)
	}
}

// signalPoll registers the sender while holding c.mu so Close cannot close
// the poll channel concurrently. A blocked send is canceled by Close.
func (c *Client) signalPoll() bool {
	c.mu.RLock()
	if c.closed || c.polled == nil {
		c.mu.RUnlock()
		return false
	}
	poll := c.polled
	pollStop := c.pollStop
	c.pollSenders.Add(1)
	c.mu.RUnlock()
	defer c.pollSenders.Done()

	select {
	case poll <- struct{}{}:
		return true
	case <-pollStop:
		return false
	}
}

func (c *Client) recv(stream gnmipb.GNMI_SubscribeServer) {
	defer c.Close()

	for {
		log.V(5).Infof("Client %s blocking on stream.Recv()", c)
		event, err := stream.Recv()
		c.recvMsg.Add(1)

		switch err {
		default:
			log.V(1).Infof("Client %s received error: %v", c, err)
			return
		case io.EOF:
			log.V(1).Infof("Client %s received io.EOF", c)
			if c.subscribe.Mode == gnmipb.SubscriptionList_STREAM {
				// The client->server could be closed after the sending the subscription list.
				// EOF is not a indication of client is not listening.
				// Instead stream.Context() which is signaled once the underlying connection is terminated.
				log.V(1).Infof("Waiting for client '%s'", c)
				// This context is done when the client connection is terminated.
				<-stream.Context().Done()
				log.V(1).Infof("Client is done '%s'", c)
			}
			return
		case nil:
		}

		if c.subscribe.Mode == gnmipb.SubscriptionList_POLL {
			log.V(3).Infof("Client %s received Poll event: %v", c, event)
			if _, ok := event.Request.(*gnmipb.SubscribeRequest_Poll); !ok {
				return
			}
			if !c.signalPoll() {
				return
			}
			continue
		}
		log.V(1).Infof("Client %s received invalid event: %s", c, event)
	}
}

// send runs until process Queue returns an error.
func (c *Client) send(stream gnmipb.GNMI_SubscribeServer, dc sdc.Client) error {
	for {
		var val *sdc.Value
		items, err := c.q.Get(1)

		if items == nil {
			log.V(1).Infof("%v", err)
			return err
		}
		if err != nil {
			c.errors.Add(1)
			log.V(1).Infof("%v", err)
			return fmt.Errorf("unexpected queue Gext(1): %v", err)
		}

		var resp *gnmipb.SubscribeResponse

		switch v := items[0].(type) {
		case sdc.Value:
			if resp, err = sdc.ValToResp(v); err != nil {
				c.errors.Add(1)
				return err
			}
			val = &v
		default:
			log.V(1).Infof("Unknown data type %v for %s in queue", items[0], c)
			c.errors.Add(1)
		}

		c.sendMsg.Add(1)
		err = stream.Send(resp)
		if err != nil {
			log.V(1).Infof("Client %s sending error:%v", c, err)
			c.errors.Add(1)
			dc.FailedSend()
			return err
		}

		dc.SentOne(val)
		log.V(5).Infof("Client %s done sending, msg count %d, msg %v", c, c.sendMsg.Load(), resp)
	}
}
