"""Hermetic plugins consume the existing Bazel protobuf descriptor closure."""

load("@com_google_protobuf//bazel/common:proto_info.bzl", "ProtoInfo")

def _generate_impl(ctx):
    descriptors = ctx.attr.proto[ProtoInfo].transitive_descriptor_sets
    output = ctx.actions.declare_directory(ctx.label.name + "_generated")
    args = ctx.actions.args()
    args.add("--descriptor_set_in=" + ":".join([f.path for f in descriptors.to_list()]))
    args.add("--plugin=protoc-gen-factory=" + ctx.executable.plugin.path)
    args.add("--factory_out=" + ",".join(ctx.attr.opts) + ":" + output.path)
    args.add_all(ctx.attr.schemas)
    ctx.actions.run(
        executable = ctx.executable._protoc,
        arguments = [args],
        inputs = descriptors,
        tools = [ctx.attr.plugin[DefaultInfo].files_to_run],
        outputs = [output],
        env = {"BAZEL_BINDIR": ctx.bin_dir.path},
        mnemonic = "FactoryProtoGenerate",
    )
    for src, out in zip(ctx.attr.generated_paths, ctx.outputs.outs):
        ctx.actions.run_shell(
            inputs = [output],
            outputs = [out],
            arguments = [output.path + "/" + src, out.path],
            command = 'cp "$1" "$2"',
        )
    return [DefaultInfo(files = depset(ctx.outputs.outs))]

factory_generate = rule(
    implementation = _generate_impl,
    attrs = {
        "proto": attr.label(mandatory = True, providers = [ProtoInfo]),
        "plugin": attr.label(mandatory = True, executable = True, cfg = "exec"),
        "schemas": attr.string_list(mandatory = True),
        "opts": attr.string_list(),
        "generated_paths": attr.string_list(mandatory = True),
        "outs": attr.output_list(mandatory = True),
        "_protoc": attr.label(default = "@com_google_protobuf//:protoc", executable = True, cfg = "exec"),
    },
)

def _assets_impl(ctx):
    out = ctx.actions.declare_directory(ctx.label.name)
    ctx.actions.run_shell(inputs = [ctx.file.src], outputs = [out], arguments = [ctx.file.src.path, out.path], command = 'mkdir -p "$2"; cp -R "$1"/. "$2"/')
    return [DefaultInfo(files = depset([out]))]

asset_directory = rule(implementation = _assets_impl, attrs = {"src": attr.label(allow_single_file = True, mandatory = True, cfg = "exec")})
