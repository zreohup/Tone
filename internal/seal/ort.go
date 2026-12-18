//go:build cgo && !windows

package seal

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define TONE_ORT_API_VERSION 14
#define TONE_ORT_MAX_TENSORS 8

typedef struct OrtApiBase OrtApiBase;
typedef struct OrtApi OrtApi;
typedef struct OrtStatus OrtStatus;
typedef struct OrtEnv OrtEnv;
typedef struct OrtSession OrtSession;
typedef struct OrtSessionOptions OrtSessionOptions;
typedef struct OrtRunOptions OrtRunOptions;
typedef struct OrtMemoryInfo OrtMemoryInfo;
typedef struct OrtValue OrtValue;
typedef struct OrtTypeInfo OrtTypeInfo;
typedef struct OrtTensorTypeAndShapeInfo OrtTensorTypeAndShapeInfo;
typedef struct OrtAllocator OrtAllocator;
typedef struct OrtCustomOpDomain OrtCustomOpDomain;

struct OrtApiBase {
	const OrtApi* (*GetApi)(uint32_t version);
	const char* (*GetVersionString)(void);
};

// Official ABI-frozen ONNX Runtime C API v14 function table (named struct fields, zero numeric indexing).
struct OrtApi {
	OrtStatus* (*CreateStatus)(int code, const char* msg);
	int (*GetErrorCode)(const OrtStatus* status);
	const char* (*GetErrorMessage)(const OrtStatus* status);
	OrtStatus* (*CreateEnv)(int log_severity_level, const char* logid, OrtEnv** out);
	OrtStatus* (*CreateEnvWithCustomLogger)(void* logging_function, void* logger_param, int log_severity_level, const char* logid, OrtEnv** out);
	OrtStatus* (*EnableTelemetryEvents)(const OrtEnv* env);
	OrtStatus* (*DisableTelemetryEvents)(const OrtEnv* env);
	OrtStatus* (*CreateSession)(const OrtEnv* env, const char* model_path, const OrtSessionOptions* options, OrtSession** out);
	OrtStatus* (*CreateSessionFromArray)(const OrtEnv* env, const void* model_data, size_t model_data_length, const OrtSessionOptions* options, OrtSession** out);
	OrtStatus* (*Run)(OrtSession* session, const OrtRunOptions* run_options, const char* const* input_names, const OrtValue* const* inputs, size_t input_len, const char* const* output_names, size_t output_names_len, OrtValue** outputs);
	OrtStatus* (*CreateSessionOptions)(OrtSessionOptions** options);
	OrtStatus* (*SetOptimizedModelFilePath)(OrtSessionOptions* options, const char* optimized_model_filepath);
	OrtStatus* (*CloneSessionOptions)(const OrtSessionOptions* in_options, OrtSessionOptions** out_options);
	OrtStatus* (*SetSessionExecutionMode)(OrtSessionOptions* options, int execution_mode);
	OrtStatus* (*EnableProfiling)(OrtSessionOptions* options, const char* profile_file_prefix);
	OrtStatus* (*DisableProfiling)(OrtSessionOptions* options);
	OrtStatus* (*EnableMemPattern)(OrtSessionOptions* options);
	OrtStatus* (*DisableMemPattern)(OrtSessionOptions* options);
	OrtStatus* (*EnableCpuMemArena)(OrtSessionOptions* options);
	OrtStatus* (*DisableCpuMemArena)(OrtSessionOptions* options);
	OrtStatus* (*SetSessionLogId)(OrtSessionOptions* options, const char* logid);
	OrtStatus* (*SetSessionLogVerbosityLevel)(OrtSessionOptions* options, int session_log_verbosity_level);
	OrtStatus* (*SetSessionLogSeverityLevel)(OrtSessionOptions* options, int session_log_severity_level);
	OrtStatus* (*SetSessionGraphOptimizationLevel)(OrtSessionOptions* options, int graph_optimization_level);
	OrtStatus* (*SetIntraOpNumThreads)(OrtSessionOptions* options, int intra_op_num_threads);
	OrtStatus* (*SetInterOpNumThreads)(OrtSessionOptions* options, int inter_op_num_threads);
	OrtStatus* (*CreateCustomOpDomain)(const char* domain, OrtCustomOpDomain** out);
	OrtStatus* (*CustomOpDomain_Add)(OrtCustomOpDomain* custom_op_domain, const void* op);
	OrtStatus* (*AddCustomOpDomain)(OrtSessionOptions* options, OrtCustomOpDomain* custom_op_domain);
	OrtStatus* (*RegisterCustomOpsLibrary)(OrtSessionOptions* options, const char* library_path, void** library_handle);
	OrtStatus* (*SessionGetInputCount)(const OrtSession* session, size_t* out);
	OrtStatus* (*SessionGetOutputCount)(const OrtSession* session, size_t* out);
	OrtStatus* (*SessionGetOverridableInitializerCount)(const OrtSession* session, size_t* out);
	OrtStatus* (*SessionGetInputTypeInfo)(const OrtSession* session, size_t index, OrtTypeInfo** type_info);
	OrtStatus* (*SessionGetOutputTypeInfo)(const OrtSession* session, size_t index, OrtTypeInfo** type_info);
	OrtStatus* (*SessionGetOverridableInitializerTypeInfo)(const OrtSession* session, size_t index, OrtTypeInfo** type_info);
	OrtStatus* (*SessionGetInputName)(const OrtSession* session, size_t index, OrtAllocator* allocator, char** value);
	OrtStatus* (*SessionGetOutputName)(const OrtSession* session, size_t index, OrtAllocator* allocator, char** value);
	OrtStatus* (*SessionGetOverridableInitializerName)(const OrtSession* session, size_t index, OrtAllocator* allocator, char** value);
	OrtStatus* (*CreateRunOptions)(OrtRunOptions** out);
	OrtStatus* (*RunOptionsSetRunLogVerbosityLevel)(OrtRunOptions* options, int log_verbosity_level);
	OrtStatus* (*RunOptionsSetRunLogSeverityLevel)(OrtRunOptions* options, int log_severity_level);
	OrtStatus* (*RunOptionsSetRunTag)(OrtRunOptions* options, const char* run_tag);
	OrtStatus* (*RunOptionsGetRunLogVerbosityLevel)(const OrtRunOptions* options, int* log_verbosity_level);
	OrtStatus* (*RunOptionsGetRunLogSeverityLevel)(const OrtRunOptions* options, int* log_severity_level);
	OrtStatus* (*RunOptionsGetRunTag)(const OrtRunOptions* options, const char** run_tag);
	OrtStatus* (*RunOptionsSetTerminate)(OrtRunOptions* options);
	OrtStatus* (*RunOptionsUnsetTerminate)(OrtRunOptions* options);
	OrtStatus* (*CreateTensorAsOrtValue)(OrtAllocator* allocator, const int64_t* shape, size_t shape_len, int type, OrtValue** out);
	OrtStatus* (*CreateTensorWithDataAsOrtValue)(const OrtMemoryInfo* info, void* p_data, size_t p_data_len, const int64_t* shape, size_t shape_len, int type, OrtValue** out);
	OrtStatus* (*IsTensor)(const OrtValue* value, int* out);
	OrtStatus* (*GetTensorMutableData)(OrtValue* value, void** out);
	OrtStatus* (*FillStringTensor)(OrtValue* value, const char* const* s, size_t s_len);
	OrtStatus* (*GetStringTensorDataLength)(const OrtValue* value, size_t* len);
	OrtStatus* (*GetStringTensorContent)(const OrtValue* value, void* s, size_t s_len, size_t* offsets, size_t offsets_len);
	OrtStatus* (*CastTypeInfoToTensorInfo)(const OrtTypeInfo* type_info, const OrtTensorTypeAndShapeInfo** out);
	OrtStatus* (*GetOnnxTypeFromTypeInfo)(const OrtTypeInfo* type_info, int* out);
	OrtStatus* (*CreateTensorTypeAndShapeInfo)(OrtTensorTypeAndShapeInfo** out);
	OrtStatus* (*SetTensorElementType)(OrtTensorTypeAndShapeInfo* info, int type);
	OrtStatus* (*SetDimensions)(OrtTensorTypeAndShapeInfo* info, const int64_t* dim_values, size_t dim_count);
	OrtStatus* (*GetTensorElementType)(const OrtTensorTypeAndShapeInfo* info, int* out);
	OrtStatus* (*GetDimensionsCount)(const OrtTensorTypeAndShapeInfo* info, size_t* out);
	OrtStatus* (*GetDimensions)(const OrtTensorTypeAndShapeInfo* info, int64_t* dim_values, size_t dim_values_length);
	OrtStatus* (*GetSymbolicDimensions)(const OrtTensorTypeAndShapeInfo* info, const char* dim_params[], size_t dim_params_length);
	OrtStatus* (*GetTensorShapeElementCount)(const OrtTensorTypeAndShapeInfo* info, size_t* out);
	OrtStatus* (*GetTensorTypeAndShape)(const OrtValue* value, OrtTensorTypeAndShapeInfo** out);
	OrtStatus* (*GetTypeInfo)(const OrtValue* value, OrtTypeInfo** out);
	OrtStatus* (*GetValueType)(const OrtValue* value, int* out);
	OrtStatus* (*CreateMemoryInfo)(const char* name, int type, int id, int mem_type, OrtMemoryInfo** out);
	OrtStatus* (*CreateCpuMemoryInfo)(int type, int mem_type, OrtMemoryInfo** out);
	OrtStatus* (*CompareMemoryInfo)(const OrtMemoryInfo* info1, const OrtMemoryInfo* info2, int* out);
	OrtStatus* (*MemoryInfoGetName)(const OrtMemoryInfo* ptr, const char** out);
	OrtStatus* (*MemoryInfoGetId)(const OrtMemoryInfo* ptr, int* out);
	OrtStatus* (*MemoryInfoGetMemType)(const OrtMemoryInfo* ptr, int* out);
	OrtStatus* (*MemoryInfoGetType)(const OrtMemoryInfo* ptr, int* out);
	OrtStatus* (*AllocatorAlloc)(OrtAllocator* ort_allocator, size_t size, void** out);
	OrtStatus* (*AllocatorFree)(OrtAllocator* ort_allocator, void* p);
	OrtStatus* (*AllocatorGetInfo)(const OrtAllocator* ort_allocator, const OrtMemoryInfo** out);
	OrtStatus* (*GetAllocatorWithDefaultOptions)(OrtAllocator** out);
	OrtStatus* (*AddFreeDimensionOverride)(OrtSessionOptions* options, const char* dim_denotation, int64_t dim_value);
	OrtStatus* (*GetValue)(const OrtValue* value, int index, OrtAllocator* allocator, OrtValue** out);
	OrtStatus* (*GetValueCount)(const OrtValue* value, size_t* out);
	OrtStatus* (*CreateValue)(const OrtValue* const* in, size_t num_values, int value_type, OrtValue** out);
	OrtStatus* (*CreateOpaqueValue)(const char* domain_name, const char* type_name, const void* data_container, size_t data_container_size, OrtValue** out);
	OrtStatus* (*GetOpaqueValue)(const char* domain_name, const char* type_name, const OrtValue* in, void* data_container, size_t data_container_size);
	OrtStatus* (*KernelInfoGetAttribute_float)(const void* info, const char* name, float* out);
	OrtStatus* (*KernelInfoGetAttribute_int64)(const void* info, const char* name, int64_t* out);
	OrtStatus* (*KernelInfoGetAttribute_string)(const void* info, const char* name, char* out, size_t* size);
	OrtStatus* (*KernelContext_GetInputCount)(const void* context, size_t* out);
	OrtStatus* (*KernelContext_GetOutputCount)(const void* context, size_t* out);
	OrtStatus* (*KernelContext_GetInput)(const void* context, size_t index, const OrtValue** out);
	OrtStatus* (*KernelContext_GetOutput)(void* context, size_t index, const int64_t* dim_values, size_t dim_count, OrtValue** out);
	void (*ReleaseEnv)(OrtEnv* input);
	void (*ReleaseStatus)(OrtStatus* input);
	void (*ReleaseMemoryInfo)(OrtMemoryInfo* input);
	void (*ReleaseSession)(OrtSession* input);
	void (*ReleaseValue)(OrtValue* input);
	void (*ReleaseRunOptions)(OrtRunOptions* input);
	void (*ReleaseTypeInfo)(OrtTypeInfo* input);
	void (*ReleaseTensorTypeAndShapeInfo)(OrtTensorTypeAndShapeInfo* input);
	void (*ReleaseSessionOptions)(OrtSessionOptions* input);
};

typedef struct {
	void* handle;
	const OrtApi* api;
	OrtEnv* env;
	OrtMemoryInfo* mem;
} tone_ort_ctx;

typedef struct {
	const char* name;
	void* data;
	size_t byte_len;
	const int64_t* shape;
	size_t shape_len;
	int elem_type;
} tone_ort_tensor_in;

typedef struct {
	const char* name;
	void* data;
	size_t byte_len;
} tone_ort_tensor_out;

static int tone_ort_init(const char* lib_path, tone_ort_ctx* ctx, char* err_buf, size_t err_len) {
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
	const OrtApi* api = base->GetApi(TONE_ORT_API_VERSION);
	if (!api) {
		dlclose(h);
		snprintf(err_buf, err_len, "GetApi(%d) returned NULL", TONE_ORT_API_VERSION);
		return -4;
	}

	OrtEnv* env = NULL;
	OrtStatus* st = api->CreateEnv(3, "tone-seal", &env); // ORT_LOGGING_LEVEL_ERROR=3
	if (st) {
		snprintf(err_buf, err_len, "CreateEnv: %s", api->GetErrorMessage(st));
		api->ReleaseStatus(st);
		dlclose(h);
		return -5;
	}
	OrtStatus* st_tel = api->DisableTelemetryEvents(env);
	if (st_tel) {
		api->ReleaseStatus(st_tel);
	}
	OrtMemoryInfo* mem = NULL;
	OrtStatus* st_mem = api->CreateCpuMemoryInfo(1, 0, &mem); // OrtArenaAllocator=1, OrtMemTypeDefault=0
	if (st_mem) {
		snprintf(err_buf, err_len, "CreateCpuMemoryInfo: %s", api->GetErrorMessage(st_mem));
		api->ReleaseStatus(st_mem);
		api->ReleaseEnv(env);
		dlclose(h);
		return -6;
	}

	ctx->handle = h;
	ctx->api = api;
	ctx->env = env;
	ctx->mem = mem;
	return 0;
}

static int tone_ort_create_session_mem(tone_ort_ctx* ctx, const void* data, size_t len, int intra_threads, OrtSession** out_sess, char* err_buf, size_t err_len) {
	const OrtApi* api = ctx->api;
	OrtSessionOptions* opts = NULL;
	OrtStatus* st = api->CreateSessionOptions(&opts);
	if (st) {
		snprintf(err_buf, err_len, "CreateSessionOptions: %s", api->GetErrorMessage(st));
		api->ReleaseStatus(st);
		return -1;
	}
	if (intra_threads > 0) {
		OrtStatus* st_th = api->SetIntraOpNumThreads(opts, intra_threads);
		if (st_th) {
			api->ReleaseStatus(st_th);
		}
	}
	OrtStatus* st_s = api->CreateSessionFromArray(ctx->env, data, len, opts, out_sess);
	api->ReleaseSessionOptions(opts);
	if (st_s) {
		snprintf(err_buf, err_len, "CreateSessionFromArray: %s", api->GetErrorMessage(st_s));
		api->ReleaseStatus(st_s);
		return -2;
	}
	return 0;
}

static int tone_ort_run_multi(
	tone_ort_ctx* ctx,
	OrtSession* sess,
	const tone_ort_tensor_in* ins,
	size_t n_in,
	const tone_ort_tensor_out* outs,
	size_t n_out,
	char* err_buf,
	size_t err_len
) {
	if (n_in == 0 || n_in > TONE_ORT_MAX_TENSORS || n_out == 0 || n_out > TONE_ORT_MAX_TENSORS) {
		snprintf(err_buf, err_len, "tensor count out of range (in=%zu out=%zu)", n_in, n_out);
		return -1;
	}
	const OrtApi* api = ctx->api;
	const char* in_names[TONE_ORT_MAX_TENSORS];
	OrtValue* in_vals[TONE_ORT_MAX_TENSORS];
	const char* out_names[TONE_ORT_MAX_TENSORS];
	OrtValue* out_vals[TONE_ORT_MAX_TENSORS];
	memset(in_vals, 0, sizeof(in_vals));
	memset(out_vals, 0, sizeof(out_vals));

	for (size_t i = 0; i < n_in; i++) {
		in_names[i] = ins[i].name;
		OrtStatus* st = api->CreateTensorWithDataAsOrtValue(
			ctx->mem,
			ins[i].data,
			ins[i].byte_len,
			ins[i].shape,
			ins[i].shape_len,
			ins[i].elem_type,
			&in_vals[i]
		);
		if (st) {
			snprintf(err_buf, err_len, "CreateTensor(%s): %s", ins[i].name, api->GetErrorMessage(st));
			api->ReleaseStatus(st);
			for (size_t j = 0; j < i; j++) {
				if (in_vals[j]) api->ReleaseValue(in_vals[j]);
			}
			return -2;
		}
	}
	for (size_t i = 0; i < n_out; i++) {
		out_names[i] = outs[i].name;
	}

	OrtStatus* st = api->Run(
		sess,
		NULL,
		in_names,
		(const OrtValue* const*)in_vals,
		n_in,
		out_names,
		n_out,
		out_vals
	);
	for (size_t i = 0; i < n_in; i++) {
		if (in_vals[i]) api->ReleaseValue(in_vals[i]);
	}
	if (st) {
		snprintf(err_buf, err_len, "Run: %s", api->GetErrorMessage(st));
		api->ReleaseStatus(st);
		for (size_t i = 0; i < n_out; i++) {
			if (out_vals[i]) api->ReleaseValue(out_vals[i]);
		}
		return -3;
	}

	for (size_t i = 0; i < n_out; i++) {
		void* raw_out = NULL;
		st = api->GetTensorMutableData(out_vals[i], &raw_out);
		if (st) {
			snprintf(err_buf, err_len, "GetTensorMutableData(%s): %s", outs[i].name, api->GetErrorMessage(st));
			api->ReleaseStatus(st);
			for (size_t j = 0; j < n_out; j++) {
				if (out_vals[j]) api->ReleaseValue(out_vals[j]);
			}
			return -4;
		}
		memcpy(outs[i].data, raw_out, outs[i].byte_len);
	}
	for (size_t i = 0; i < n_out; i++) {
		if (out_vals[i]) api->ReleaseValue(out_vals[i]);
	}
	return 0;
}

static void tone_ort_release_session(tone_ort_ctx* ctx, OrtSession* sess) {
	if (ctx && ctx->api && sess) {
		ctx->api->ReleaseSession(sess);
	}
}

static void tone_ort_close(tone_ort_ctx* ctx) {
	if (!ctx || !ctx->api) return;
	if (ctx->mem) ctx->api->ReleaseMemoryInfo(ctx->mem);
	if (ctx->env) ctx->api->ReleaseEnv(ctx->env);
	if (ctx->handle) dlclose(ctx->handle);
	memset(ctx, 0, sizeof(*ctx));
}
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"
)

const (
	ortElemTypeFloat32 = 1 // ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT
	ortElemTypeInt64   = 7 // ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64
)

type ortTensorIn struct {
	Name     string
	ElemType int
	Data     unsafe.Pointer
	ByteLen  int
	Shape    []int64
}

type ortTensorOut struct {
	Name    string
	Data    unsafe.Pointer
	ByteLen int
}

type ortSession struct {
	mu      sync.Mutex
	ctx     C.tone_ort_ctx
	session *C.OrtSession
	closed  bool
}

func newORTMemorySession(libPath string, modelBytes []byte, intraThreads int) (*ortSession, error) {
	if libPath == "" || len(modelBytes) == 0 {
		return nil, errors.New("seal: empty library path or model bytes")
	}
	cLib := C.CString(libPath)
	defer C.free(unsafe.Pointer(cLib))

	var errBuf [256]C.char
	var ctx C.tone_ort_ctx
	if rc := C.tone_ort_init(cLib, &ctx, &errBuf[0], C.size_t(len(errBuf))); rc != 0 {
		return nil, fmt.Errorf("seal: ort init (%d): %s", rc, C.GoString(&errBuf[0]))
	}

	var sess *C.OrtSession
	rc := C.tone_ort_create_session_mem(
		&ctx,
		unsafe.Pointer(&modelBytes[0]),
		C.size_t(len(modelBytes)),
		C.int(intraThreads),
		&sess,
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if rc != 0 {
		C.tone_ort_close(&ctx)
		return nil, fmt.Errorf("seal: ort CreateSessionFromArray (%d): %s", rc, C.GoString(&errBuf[0]))
	}

	return &ortSession{
		ctx:     ctx,
		session: sess,
	}, nil
}

func (s *ortSession) runTensors(inputs []ortTensorIn, outputs []ortTensorOut) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.session == nil {
		return errors.New("seal: ort session closed")
	}
	if len(inputs) == 0 || len(inputs) > C.TONE_ORT_MAX_TENSORS || len(outputs) == 0 || len(outputs) > C.TONE_ORT_MAX_TENSORS {
		return errors.New("seal: invalid tensor count")
	}

	var cIns [C.TONE_ORT_MAX_TENSORS]C.tone_ort_tensor_in
	var cOuts [C.TONE_ORT_MAX_TENSORS]C.tone_ort_tensor_out
	var cAllocs []unsafe.Pointer
	var outBufs [C.TONE_ORT_MAX_TENSORS]unsafe.Pointer
	defer func() {
		for _, ptr := range cAllocs {
			C.free(ptr)
		}
	}()

	for i, in := range inputs {
		if in.Data == nil || in.ByteLen <= 0 || len(in.Shape) == 0 {
			return fmt.Errorf("seal: empty input tensor %q", in.Name)
		}
		cname := C.CString(in.Name)
		cAllocs = append(cAllocs, unsafe.Pointer(cname))

		cData := C.malloc(C.size_t(in.ByteLen))
		cAllocs = append(cAllocs, cData)
		copy(unsafe.Slice((*byte)(cData), in.ByteLen), unsafe.Slice((*byte)(in.Data), in.ByteLen))

		shPtr := (*C.int64_t)(C.malloc(C.size_t(len(in.Shape)) * C.size_t(unsafe.Sizeof(C.int64_t(0)))))
		cAllocs = append(cAllocs, unsafe.Pointer(shPtr))
		shSlice := unsafe.Slice(shPtr, len(in.Shape))
		for k, d := range in.Shape {
			shSlice[k] = C.int64_t(d)
		}
		cIns[i] = C.tone_ort_tensor_in{
			name:      cname,
			data:      cData,
			byte_len:  C.size_t(in.ByteLen),
			shape:     shPtr,
			shape_len: C.size_t(len(in.Shape)),
			elem_type: C.int(in.ElemType),
		}
	}

	for i, out := range outputs {
		if out.Data == nil || out.ByteLen <= 0 {
			return fmt.Errorf("seal: empty output tensor %q", out.Name)
		}
		cname := C.CString(out.Name)
		cAllocs = append(cAllocs, unsafe.Pointer(cname))

		cData := C.malloc(C.size_t(out.ByteLen))
		cAllocs = append(cAllocs, cData)
		outBufs[i] = cData

		cOuts[i] = C.tone_ort_tensor_out{
			name:     cname,
			data:     cData,
			byte_len: C.size_t(out.ByteLen),
		}
	}

	var errBuf [256]C.char
	rc := C.tone_ort_run_multi(
		&s.ctx,
		s.session,
		&cIns[0],
		C.size_t(len(inputs)),
		&cOuts[0],
		C.size_t(len(outputs)),
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if rc != 0 {
		return fmt.Errorf("seal: ort run (%d): %s", rc, C.GoString(&errBuf[0]))
	}
	for i, out := range outputs {
		copy(unsafe.Slice((*byte)(out.Data), out.ByteLen), unsafe.Slice((*byte)(outBufs[i]), out.ByteLen))
	}
	runtime.KeepAlive(inputs)
	runtime.KeepAlive(outputs)
	return nil
}

func (s *ortSession) runFloat32(inName string, inData []float32, inShape []int64, outName string, outBuf []float32) error {
	if len(inData) == 0 || len(inShape) == 0 || len(outBuf) == 0 {
		return errors.New("seal: empty tensor input or output buffer")
	}
	err := s.runTensors(
		[]ortTensorIn{{
			Name:     inName,
			ElemType: ortElemTypeFloat32,
			Data:     unsafe.Pointer(&inData[0]),
			ByteLen:  len(inData) * 4,
			Shape:    inShape,
		}},
		[]ortTensorOut{{
			Name:    outName,
			Data:    unsafe.Pointer(&outBuf[0]),
			ByteLen: len(outBuf) * 4,
		}},
	)
	runtime.KeepAlive(inData)
	runtime.KeepAlive(outBuf)
	return err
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
	C.tone_ort_release_session(&s.ctx, s.session)
	s.session = nil
	C.tone_ort_close(&s.ctx)
}
