package cpp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"protogen/internal"
	_config "protogen/internal/config"
	"protogen/internal/utils"
	"protogen/logger"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// GenerateGrpcHandler 从单个源契约生成最新描述，再复用常规 handler 路由；不运行其他语言、客户端、注册表或发号步骤。
func GenerateGrpcHandler(protoPath string) error {
	sourcePath := protoPath
	if !filepath.IsAbs(sourcePath) {
		sourcePath = filepath.Join(_config.Global.Paths.OutputRoot, sourcePath)
	}
	relativePath, err := filepath.Rel(_config.Global.Paths.OutputRoot, sourcePath)
	if err != nil || relativePath == ".." || strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) || filepath.Ext(relativePath) != ".proto" {
		return fmt.Errorf("the gRPC handler source contract must be a proto file inside the current repository: %s", protoPath)
	}
	if _, err := os.Stat(sourcePath); err != nil {
		return fmt.Errorf("read gRPC handler source contract: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(_config.Global.Paths.OutputRoot)
	if err != nil {
		return err
	}
	resolvedSource, err := filepath.EvalSymlinks(sourcePath)
	if err != nil {
		return err
	}
	resolvedRelative, err := filepath.Rel(resolvedRoot, resolvedSource)
	if err != nil || resolvedRelative == ".." || strings.HasPrefix(resolvedRelative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("the gRPC handler source contract resolves outside the current repository: %s", protoPath)
	}
	protoPath = filepath.ToSlash(relativePath)
	tempDir, err := os.MkdirTemp("", "proto-gen-grpc-handler-")
	if err != nil {
		return fmt.Errorf("create temporary descriptor directory: %w", err)
	}
	defer func() {
		if err := removeGrpcHandlerTempDir(tempDir); err != nil {
			logger.Global.Warn("Failed to clean up the temporary gRPC descriptor directory", zap.String("path", tempDir), zap.Error(err))
		}
	}()
	descriptorPath := filepath.Join(tempDir, "handler.desc")
	args := []string{"--descriptor_set_out=" + filepath.ToSlash(descriptorPath), "--include_imports"}
	for _, includePath := range []string{_config.Global.Paths.OutputRoot, _config.Global.Paths.ProtobufDir} {
		if includePath != "" {
			args = append(args, "--proto_path="+filepath.ToSlash(includePath))
		}
	}
	args = append(args, protoPath)
	if err := utils.RunProtoc(args, "generate the descriptor set for a single gRPC handler"); err != nil {
		return err
	}
	data, err := os.ReadFile(descriptorPath)
	if err != nil {
		return fmt.Errorf("read the newly generated gRPC descriptor set: %w", err)
	}
	return generateGrpcHandlerFromDescriptor(protoPath, data)
}

func generateGrpcHandlerFromDescriptor(protoPath string, data []byte) error {
	var descriptorSet descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(data, &descriptorSet); err != nil {
		return fmt.Errorf("parse gRPC descriptor set: %w", err)
	}
	var targetMethods internal.RPCMethods
	for _, file := range descriptorSet.GetFile() {
		if file.GetName() != protoPath {
			continue
		}
		for _, service := range file.GetService() {
			if internal.IsClientProtocolService(service) || internal.IsPlayerService(service) {
				continue
			}
			var methods internal.RPCMethods
			for index, method := range service.GetMethod() {
				methods = append(methods, &internal.MethodInfo{
					ProtoFileInfo: internal.ProtoFileInfo{Fd: file, ServiceDescriptorProto: service},
					Index:         uint64(index), MethodDescriptorProto: method,
				})
			}
			if len(methods) == 0 || (!IsBattleNodeGrpcHandler(&methods) && !IsSceneNodeGrpcHandler(&methods)) {
				continue
			}
			if targetMethods != nil {
				return fmt.Errorf("the file has more than one gRPC service to generate, so the handler outputs would collide: %s", protoPath)
			}
			targetMethods = methods
		}
	}
	if len(targetMethods) == 0 {
		return fmt.Errorf("the source contract has no internal gRPC handler configured for generation: %s", protoPath)
	}
	directory := _config.Global.PathLists.MethodHandlerDirectories.SceneNodeGrpc
	if IsBattleNodeGrpcHandler(&targetMethods) {
		directory = _config.Global.PathLists.MethodHandlerDirectories.BattleNodeGrpc
	}
	if directory == "" {
		return fmt.Errorf("the internal gRPC handler output directory is not configured: %s", protoPath)
	}
	// 并行写入之前先完整渲染两份输入；任一守护段非法时不能先覆盖另一份文件。
	first := targetMethods[0]
	headerPath := directory + first.FileBaseNameNoEx() + _config.Global.FileExtensions.GrpcHandlerH
	cppPath := directory + strings.ToLower(first.FileBaseNameNoEx()) + _config.Global.FileExtensions.GrpcHandlerCpp
	if _, err := internal.GetGrpcServiceHandlerHeadFromFileStr(headerPath, targetMethods); err != nil {
		return err
	}
	_ = internal.GetGrpcServiceHandlerCppStr(cppPath, targetMethods, "", "")
	var wg sync.WaitGroup
	ProcessAllHandlers(&wg, targetMethods)
	wg.Wait()
	return nil
}

func removeGrpcHandlerTempDir(tempDir string) error {
	tempRoot, err := filepath.Abs(os.TempDir())
	if err != nil {
		return err
	}
	target, err := filepath.Abs(tempDir)
	if err != nil {
		return err
	}
	tempRoot, err = filepath.EvalSymlinks(tempRoot)
	if err != nil {
		return err
	}
	target, err = filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	relativePath, err := filepath.Rel(tempRoot, target)
	if err != nil || filepath.Dir(relativePath) != "." || !strings.HasPrefix(relativePath, "proto-gen-grpc-handler-") {
		return fmt.Errorf("refusing to clean up a path outside the temporary directory: %s", tempDir)
	}
	return os.RemoveAll(target)
}
