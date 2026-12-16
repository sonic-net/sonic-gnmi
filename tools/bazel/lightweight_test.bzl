"""Fixture-free canonical tests and a separate, transitive CGO-off build."""

load("@bazel_skylib//rules:build_test.bzl", "build_test")
load("@io_bazel_rules_go//go:def.bzl", "go_test")

def _compile_settings_impl(_settings, _attr):
    return {
        "@io_bazel_rules_go//go/config:pure": True,
        "@io_bazel_rules_go//go/config:race": False,
    }

_compile_settings = transition(
    implementation = _compile_settings_impl,
    inputs = [],
    outputs = [
        "@io_bazel_rules_go//go/config:pure",
        "@io_bazel_rules_go//go/config:race",
    ],
)

def _noinline_settings_impl(_settings, _attr):
    return {"@io_bazel_rules_go//go/config:gc_goopts": ["-N", "-l"]}

_noinline_settings = transition(
    implementation = _noinline_settings_impl,
    inputs = [],
    outputs = ["@io_bazel_rules_go//go/config:gc_goopts"],
)

def _boundary_impl(target, ctx):
    if target.label.repo_name.split("+")[0] in ["sonic-mgmt-common", "sonic-swss-common"] or (
        target.label.package == "tools/bazel" and target.label.name == "test_runtime"
    ):
        fail("Forbidden lightweight native dependency: %s" % target.label)
    if hasattr(ctx.rule.attr, "importpath"):
        path = ctx.rule.attr.importpath
        if path.startswith((
            "github.com/Azure/sonic-mgmt-common",
            "github.com/sonic-net/sonic-mgmt-common",
            "github.com/sonic-net/sonic-swss-common",
            "github.com/msteinert/pam",
        )):
            fail("Forbidden lightweight Go dependency: %s (%s)" % (path, target.label))
        prefix = "github.com/sonic-net/sonic-gnmi/"
        if path.startswith(prefix):
            relative = path[len(prefix):]
            if not relative.startswith(("internal/", "pkg/", "cmd/", "proto/", "testdata/tls")) or relative == "cmd/telemetry":
                fail("Forbidden lightweight Go dependency: %s (%s)" % (path, target.label))
    return []

lightweight_boundary = aspect(
    implementation = _boundary_impl,
    attr_aspects = ["deps", "embed", "srcs", "data", "actual"],
)

def _binary_impl(ctx):
    binary = ctx.attr.binary[0][DefaultInfo]
    return [DefaultInfo(files = binary.files)]

_compile_binary = rule(
    implementation = _binary_impl,
    attrs = {
        "binary": attr.label(cfg = _compile_settings, aspects = [lightweight_boundary]),
        "_allowlist_function_transition": attr.label(
            default = "@bazel_tools//tools/allowlists/function_transition_allowlist",
        ),
    },
)

def _executable_impl(ctx):
    target = ctx.attr.binary[0]
    binary = target[DefaultInfo]
    executable = ctx.actions.declare_file(ctx.label.name)
    ctx.actions.symlink(
        output = executable,
        target_file = binary.files_to_run.executable,
        is_executable = True,
    )
    return [
        DefaultInfo(
            executable = executable,
            runfiles = ctx.runfiles(files = [binary.files_to_run.executable]).merge(binary.default_runfiles),
        ),
        target[RunEnvironmentInfo],
    ]

_noinline_test = rule(
    implementation = _executable_impl,
    test = True,
    attrs = {
        "binary": attr.label(cfg = _noinline_settings, aspects = [lightweight_boundary]),
        "_allowlist_function_transition": attr.label(
            default = "@bazel_tools//tools/allowlists/function_transition_allowlist",
        ),
    },
)

def lightweight_go_test(name, **kwargs):
    """Keep original assertions; no Redis/model/native runtime wrapper."""
    go_test(
        name = name + "_binary",
        tags = ["manual", "lightweight-sources"],
        race = "on",
        gc_linkopts = ["-extldflags", "-no-pie"],
        **kwargs
    )
    _noinline_test(
        name = name,
        binary = ":" + name + "_binary",
        tags = ["lightweight"],
    )
    # A distinct non-race binary checks production, internal and external tests
    # with CGO disabled. Race builds necessarily require CGO and a C compiler.
    go_test(
        name = name + "_compile_binary",
        tags = ["manual"],
        **kwargs
    )
    _compile_binary(
        name = name + "_compile",
        testonly = True,
        binary = ":" + name + "_compile_binary",
        tags = ["manual"],
    )
    build_test(
        name = name + "_compile_test",
        targets = [":" + name + "_compile"],
        tags = ["lightweight"],
    )
