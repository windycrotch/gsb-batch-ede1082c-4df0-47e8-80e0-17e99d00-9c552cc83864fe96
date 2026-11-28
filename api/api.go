package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"

	"github.com/OmGuptaIND/pipeline"
	"github.com/OmGuptaIND/store"
	"github.com/gofiber/fiber/v3"
)

// ApiServerOptions defines the configuration options for the ApiServer.
type ApiServerOptions struct {
	Port int
	Wg   *sync.WaitGroup
}

// ApiServer represents an HTTP server that provides endpoints to manage media nodes.
type ApiServer struct {
	ctx  context.Context
	app  *fiber.App
	opts ApiServerOptions
	done chan bool
}

// NewApiServer initializes a new API server with the specified options.
func NewApiServer(ctx context.Context, opts ApiServerOptions) *ApiServer {
	app := fiber.New(fiber.Config{
		ErrorHandler: errorHandler,
	})

	apiServer := &ApiServer{
		ctx:  ctx,
		app:  app,
		opts: opts,
		done: make(chan bool, 1),
	}

	app.Get("/ping", apiServer.pingHandler)
	app.Post("/start-recording", apiServer.startRecording)
	app.Patch("/stop-recording", apiServer.stopRecording)
	app.Use(apiServer.notFoundHandler)

	return apiServer
}

// NewApiServerWithPort is a convenience constructor binding the server to an
// explicit port. It exists primarily so tests can pick a free port; the
// production entry point remains NewApiServer.
func NewApiServerWithPort(ctx context.Context, port int) *ApiServer {
	return NewApiServer(ctx, ApiServerOptions{Port: port})
}

// Done returns a channel that will be closed when the server is done.
func (a *ApiServer) Done() <-chan bool {
	return a.done
}

// `helloHandler` responds with a simple greeting.
func (a *ApiServer) pingHandler(c fiber.Ctx) error {
	return c.SendString("pong")
}

func (a *ApiServer) startRecording(c fiber.Ctx) error {
	var req StartRecordingRequest

	err := json.Unmarshal(c.Body(), &req)

	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "Invalid request payload")
	}

	opts := &pipeline.NewPipelineOptions{
		RecordUrl: req.RecordUrl,
		StreamUrl: req.StreamUrl,
	}

	p, err := pipeline.NewPipeline(a.ctx, opts)

	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "Failed to start recording pipeline")
	}

	// Start performs its own rollback on failure, so a non-nil error means
	// every resource created during the attempt has already been reclaimed
	// (or an explicit rollback failure was logged). Nothing is registered in
	// the store until the whole pipeline is up.
	if err := p.Start(); err != nil {
		log.Println("Error Occured Starting Pipeline", err)
		return fiber.NewError(fiber.StatusInternalServerError, "Failed to start recording pipeline")
	}

	// Register only after the whole pipeline is up. A collision means another
	// entry (running, stopping or a tombstone) still owns the ID; roll the new
	// one back rather than overwriting the in-flight pipeline.
	if err := store.GetStore(&a.ctx).AddPipeLine(p.ID, p); err != nil {
		log.Println("Failed to register pipeline", err)

		if _, stopErr := p.Stop(); stopErr != nil {
			log.Println("Error rolling back unregistered pipeline", stopErr)
		}

		return fiber.NewError(fiber.StatusConflict, "Pipeline id is already in use")
	}

	return c.JSON(StartRecordingResponse{
		Status: "Recording Pipeline started",
		Id:     p.ID,
	})
}

func (a *ApiServer) stopRecording(c fiber.Ctx) error {
	log.Println("Stoppping Stream Called")
	var req StopRecordingRequest

	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "Invalid request payload")
	}

	p, ok := store.GetStore(&a.ctx).GetPipeline(req.Id)

	if !ok {
		// The ID was never registered. Pipelines that finished stopping stay
		// registered as tombstones, so this can only mean an unknown ID.
		return fiber.NewError(fiber.StatusNotFound, "Pipeline not found")
	}

	resp, err := p.Stop()

	if err != nil {
		if errors.Is(err, pipeline.ErrPipelineAlreadyStopped) {
			// A previous stop call already finished the teardown. The pipeline
			// is no longer stoppable; this is a client conflict, not a crash.
			return fiber.NewError(fiber.StatusConflict, "Pipeline has already been stopped")
		}

		log.Println("Error Occured Stopping Pipeline", err)
		return fiber.NewError(fiber.StatusInternalServerError, "Failed to stop recording pipeline")
	}

	// Keep the pipeline in the store as a tombstone: further stop calls must
	// get a deterministic "already stopped" response instead of a misleading
	// "not found", and the ID must never become stoppable again.
	return c.JSON(StopRecordingResponse{
		Status:       "Recording stopped",
		Id:           p.ID,
		RecordingUrl: *resp.Recording_Url,
	})
}

// errorHandler handles all internal server errors.
func errorHandler(c fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	msg := "Internal Server Error"
	if e, ok := err.(*fiber.Error); ok {
		code = e.Code
		msg = e.Message
	}
	c.Set(fiber.HeaderContentType, fiber.MIMETextPlainCharsetUTF8)
	log.Printf("Error %d: %s\n", code, msg)
	return c.Status(code).SendString(msg)
}

// `notFoundHandler` handles unmatched routes.
func (a *ApiServer) notFoundHandler(c fiber.Ctx) error {
	return fiber.NewError(fiber.StatusNotFound, "Resource not found")
}

// Start begins listening on the configured port.
func (a *ApiServer) Start() <-chan struct{} {
	addr := fmt.Sprintf(":%d", a.opts.Port)
	startedChan := make(chan struct{})

	go func() {
		err := a.app.Listen(addr, fiber.ListenConfig{
			ListenerNetwork:       "tcp",
			DisableStartupMessage: true,
			GracefulContext:       a.ctx,
			OnShutdownError: func(err error) {
				log.Printf("error shutting down the server: %v\n", err)
				close(a.done)
			},
			OnShutdownSuccess: func() {
				log.Println("server shutdown successfully")
				close(a.done)
			},
			ListenerAddrFunc: func(net.Addr) {
				log.Printf("apiServer listening on :%d \n", a.opts.Port)
				close(startedChan)
			},
		})

		if err != nil {
			log.Printf("Error starting the server: %v\n", err)
			close(startedChan)
		}
	}()

	return startedChan
}

// Close gracefully shuts down the server.
func (a *ApiServer) Close() error {
	log.Println("closing the API server")

	return a.app.Shutdown()
}
