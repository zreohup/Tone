//go:build cgo && !windows

package seal

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef struct OrtApiBase OrtApiBase;
typedef struct OrtApi OrtApi;
typedef struct OrtStatus OrtStatus;
typedef struct OrtEnv OrtEnv;
typedef struct OrtSession OrtSession;
typedef struct OrtSessionOptions OrtSessionOptions;
typedef struct OrtRunOptions OrtRunOptions;
typedef struct OrtMemoryInfo OrtMemoryInfo;
typedef struct OrtValue OrtValue;

struct OrtApiBase {
	const OrtApi* (*GetApi)(uint32_t version);
	const char* (*GetVersionString)(void);
};

typedef OrtStatus* (*fn_CreateEnv)(int log_level, const char* logid, OrtEnv** out);
typedef OrtStatus* (*fn_DisableTelemetry)(const OrtEnv* env);
typedef OrtStatus* (*fn_CreateSessionFromArray)(const OrtEnv* env, const void* data, size_t len, const OrtSessionOptions* opts, OrtSession** out);
typedef OrtStatus* (*fn_Run)(OrtSession* session, const OrtRunOptions* run_opts, const char* const* in_names, const OrtValue* const* inputs, size_t in_len, const char* const* out_names, size_t out_len, OrtValue** outputs);
typedef OrtStatus* (*fn_CreateSessionOptions)(OrtSessionOptions** out);
typedef OrtStatus* (*fn_SetIntraOpNumThreads)(OrtSessionOptions* opts, int n);
typedef OrtStatus* (*fn_CreateTensorWithData)(const OrtMemoryInfo* info, void* p_data, size_t p_len, const int64_t* shape, size_t shape_len, int elem_type, OrtValue** out);
typedef OrtStatus* (*fn_GetTensorMutableData)(OrtValue* value, void** out);
typedef OrtStatus* (*fn_CreateCpuMemoryInfo)(int alloc_type, int mem_type, OrtMemoryInfo** out);
typedef const char* (*fn_GetErrorMessage)(const OrtStatus* status);
typedef void (*fn_ReleasePtr)(void* ptr);

typedef struct {
	void* handle;
	const void** vtable;
	OrtEnv* env;
	OrtMemoryInfo* mem;
} vox_ort_ctx;

static int vox_ort_init(const char* lib_path, vox_ort_ctx* ctx, char* err_buf, size_t err_len) {
	memset(ctx, 0, sizeof(*ctx));
	void* h = dlopen(lib_path, RTLD_LAZY);
	if (!h) {
		const char* e = dlerror();
		snprintf(err_buf, err_len, "dlopen failed: %s", e ? e : "unknown");
		return -1;
	}
	typedef const OrtApiBase* (*fn_GetApiBase)(void);
	fn_GetApiBase get_base = (fn_GetApiBase)dlsym(h, "OrtGetApiBase");
	if (!get_base) {
		dlclose(h);
		snprintf(err_buf, err_len, "dlsym OrtGetApiBase failed");
		return -2;
	}
	const OrtApiBase* base = get_base();
	if (!base || !base->GetApi) {
		dlclose(h);
		snprintf(err_buf, err_len, "OrtGetApiBase returned NULL");
		return -3;
	}
	const void** vt = (const void**)base->GetApi(14);
	if (!vt) {
		dlclose(h);
		snprintf(err_buf, err_len, "GetApi(14) returned NULL");
		return -4;
	}

	fn_CreateEnv create_env = (fn_CreateEnv)vt[3];
	fn_DisableTelemetry disable_tel = (fn_DisableTelemetry)vt[6];
	fn_CreateCpuMemoryInfo create_mem = (fn_CreateCpuMemoryInfo)vt[69];
	fn_GetErrorMessage get_msg = (fn_GetErrorMessage)vt[2];
	fn_ReleasePtr rel_status = (fn_ReleasePtr)vt[93];
	fn_ReleasePtr rel_env = (fn_ReleasePtr)vt[92];

	OrtEnv* env = NULL;
	OrtStatus* st = create_env(3, "vox-seal", &env); // ORT_LOGGING_LEVEL_ERROR=3
	if (st) {
		snprintf(err_buf, err_len, "CreateEnv: %s", get_msg(st));
		rel_status(st);
		dlclose(h);
		return -5;
	}
	OrtStatus* st_tel = disable_tel(env);
	if (st_tel) {
		rel_status(st_tel);
	}
	OrtMemoryInfo* mem = NULL;
	OrtStatus* st_mem = create_mem(1, 0, &mem); // OrtArenaAllocator=1, OrtMemTypeDefault=0
	if (st_mem) {
		snprintf(err_buf, err_len, "CreateCpuMemoryInfo: %s", get_msg(st_mem));
		rel_status(st_mem);
		rel_env(env);
		dlclose(h);
		return -6;
	}

	ctx->handle = h;
	ctx->vtable = vt;
	ctx->env = env;
	ctx->mem = mem;
	return 0;
}

static int vox_ort_create_session_mem(vox_ort_ctx* ctx, const void* data, size_t len, int intra_threads, OrtSession** out_sess, char* err_buf, size_t err_len) {
	fn_CreateSessionOptions create_opts = (fn_CreateSessionOptions)ctx->vtable[10];
	fn_SetIntraOpNumThreads set_threads = (fn_SetIntraOpNumThreads)ctx->vtable[24];
	fn_CreateSessionFromArray create_mem_sess = (fn_CreateSessionFromArray)ctx->vtable[8];
	fn_GetErrorMessage get_msg = (fn_GetErrorMessage)ctx->vtable[2];
	fn_ReleasePtr rel_status = (fn_ReleasePtr)ctx->vtable[93];
	fn_ReleasePtr rel_opts = (fn_ReleasePtr)ctx->vtable[100];

	OrtSessionOptions* opts = NULL;
	OrtStatus* st = create_opts(&opts);
	if (st) {
		snprintf(err_buf, err_len, "CreateSessionOptions: %s", get_msg(st));
		rel_status(st);
		return -1;
	}
	if (intra_threads > 0) {
		OrtStatus* st_th = set_threads(opts, intra_threads);
		if (st_th) {
			rel_status(st_th);
		}
	}
	OrtStatus* st_s = create_mem_sess(ctx->env, data, len, opts, out_sess);
	rel_opts(opts);
	if (st_s) {
		snprintf(err_buf, err_len, "CreateSessionFromArray: %s", get_msg(st_s));
		rel_status(st_s);
		return -2;
	}
	return 0;
}

static int vox_ort_run_f32(
	vox_ort_ctx* ctx,
	OrtSession* sess,
	const char* in_name,
	float* in_data,
	const int64_t* in_shape,
	size_t in_shape_len,
	size_t in_bytes,
	const char* out_name,
	float* out_buf,
	size_t out_floats,
	char* err_buf,
	size_t err_len
) {
	fn_CreateTensorWithData create_tensor = (fn_CreateTensorWithData)ctx->vtable[49];
	fn_Run run_fn = (fn_Run)ctx->vtable[9];
	fn_GetTensorMutableData get_data = (fn_GetTensorMutableData)ctx->vtable[51];
	fn_GetErrorMessage get_msg = (fn_GetErrorMessage)ctx->vtable[2];
	fn_ReleasePtr rel_status = (fn_ReleasePtr)ctx->vtable[93];
	fn_ReleasePtr rel_val = (fn_ReleasePtr)ctx->vtable[96];

	OrtValue* in_val = NULL;
	OrtStatus* st = create_tensor(ctx->mem, in_data, in_bytes, in_shape, in_shape_len, 1, &in_val); // ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT = 1
	if (st) {
		snprintf(err_buf, err_len, "CreateTensor: %s", get_msg(st));
		rel_status(st);
		return -1;
	}

	const char* in_names[1] = { in_name };
	const OrtValue* inputs[1] = { in_val };
	const char* out_names[1] = { out_name };
	OrtValue* outputs[1] = { NULL };

	st = run_fn(sess, NULL, in_names, inputs, 1, out_names, 1, outputs);
	rel_val(in_val);
	if (st) {
		snprintf(err_buf, err_len, "Run: %s", get_msg(st));
		rel_status(st);
		return -2;
	}

	void* raw_out = NULL;
	st = get_data(outputs[0], &raw_out);
	if (st) {
		snprintf(err_buf, err_len, "GetTensorMutableData: %s", get_msg(st));
		rel_status(st);
		rel_val(outputs[0]);
		return -3;
	}
	memcpy(out_buf, raw_out, out_floats * sizeof(float));
	rel_val(outputs[0]);
	return 0;
}

static void vox_ort_release_session(vox_ort_ctx* ctx, OrtSession* sess) {
	if (ctx && ctx->vtable && sess) {
		fn_ReleasePtr rel_sess = (fn_ReleasePtr)ctx->vtable[95];
		rel_sess(sess);
	}
}

static void vox_ort_close(vox_ort_ctx* ctx) {
	if (!ctx || !ctx->vtable) return;
	fn_ReleasePtr rel_mem = (fn_ReleasePtr)ctx->vtable[94];
	fn_ReleasePtr rel_env = (fn_ReleasePtr)ctx->vtable[92];
	if (ctx->mem) rel_mem(ctx->mem);
	if (ctx->env) rel_env(ctx->env);
	if (ctx->handle) dlclose(ctx->handle);
	memset(ctx, 0, sizeof(*ctx));
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

type ortSession struct {
	mu      sync.Mutex
	ctx     C.vox_ort_ctx
	session *C.OrtSession
	inName  *C.char
	outName *C.char
	closed  bool
}

func newORTMemorySession(libPath string, modelBytes []byte, intraThreads int, inName, outName string) (*ortSession, error) {
	if libPath == "" || len(modelBytes) == 0 {
		return nil, errors.New("seal: empty library path or model bytes")
	}
	cLib := C.CString(libPath)
	defer C.free(unsafe.Pointer(cLib))

	var errBuf [256]C.char
	var ctx C.vox_ort_ctx
	if rc := C.vox_ort_init(cLib, &ctx, &errBuf[0], C.size_t(len(errBuf))); rc != 0 {
		return nil, fmt.Errorf("seal: ort init (%d): %s", rc, C.GoString(&errBuf[0]))
	}

	var sess *C.OrtSession
	rc := C.vox_ort_create_session_mem(
		&ctx,
		unsafe.Pointer(&modelBytes[0]),
		C.size_t(len(modelBytes)),
		C.int(intraThreads),
		&sess,
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if rc != 0 {
		C.vox_ort_close(&ctx)
		return nil, fmt.Errorf("seal: ort CreateSessionFromArray (%d): %s", rc, C.GoString(&errBuf[0]))
	}

	return &ortSession{
		ctx:     ctx,
		session: sess,
		inName:  C.CString(inName),
		outName: C.CString(outName),
	}, nil
}

func (s *ortSession) runFloat32(inData []float32, inShape []int64, outBuf []float32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.session == nil {
		return errors.New("seal: ort session closed")
	}
	if len(inData) == 0 || len(inShape) == 0 || len(outBuf) == 0 {
		return errors.New("seal: empty tensor input or output buffer")
	}
	var errBuf [256]C.char
	rc := C.vox_ort_run_f32(
		&s.ctx,
		s.session,
		s.inName,
		(*C.float)(unsafe.Pointer(&inData[0])),
		(*C.int64_t)(unsafe.Pointer(&inShape[0])),
		C.size_t(len(inShape)),
		C.size_t(len(inData)*4),
		s.outName,
		(*C.float)(unsafe.Pointer(&outBuf[0])),
		C.size_t(len(outBuf)),
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if rc != 0 {
		return fmt.Errorf("seal: ort run (%d): %s", rc, C.GoString(&errBuf[0]))
	}
	return nil
}

func (s *ortSession) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	C.vox_ort_release_session(&s.ctx, s.session)
	s.session = nil
	C.vox_ort_close(&s.ctx)
	if s.inName != nil {
		C.free(unsafe.Pointer(s.inName))
		s.inName = nil
	}
	if s.outName != nil {
		C.free(unsafe.Pointer(s.outName))
		s.outName = nil
	}
}
