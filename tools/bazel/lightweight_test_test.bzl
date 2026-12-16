"""Analysis regressions for the dependency policy, without building native code."""

load("@bazel_skylib//lib:unittest.bzl", "analysistest", "asserts")
load(":lightweight_test.bzl", "lightweight_boundary")

def _node_impl(_ctx):
    return []

_node = rule(
    implementation = _node_impl,
    attrs = {
        "deps": attr.label_list(),
        "importpath": attr.string(),
    },
)

def _forbidden_impl(ctx):
    env = analysistest.begin(ctx)
    asserts.expect_failure(env, "Forbidden lightweight Go dependency:")
    return analysistest.end(env)

_forbidden_test = analysistest.make(
    _forbidden_impl,
    expect_failure = True,
    extra_target_under_test_aspects = [lightweight_boundary],
)

def _allowed_impl(ctx):
    return analysistest.end(analysistest.begin(ctx))

_allowed_test = analysistest.make(
    _allowed_impl,
    extra_target_under_test_aspects = [lightweight_boundary],
)

def lightweight_boundary_tests():
    # These are policy inputs, not replacements for the native provider tests.
    for name, path in [
        ("swss", "github.com/sonic-net/sonic-gnmi/swsscommon"),
        ("translib", "github.com/Azure/sonic-mgmt-common/translib"),
        ("pam", "github.com/msteinert/pam"),
    ]:
        _node(
            name = name + "_policy_leaf",
            importpath = path,
            tags = ["manual"],
        )
        _node(
            name = name + "_policy_bridge",
            importpath = "github.com/sonic-net/sonic-gnmi/internal/bridge",
            deps = [":" + name + "_policy_leaf"],
            tags = ["manual"],
        )
        _forbidden_test(
            name = name + "_boundary_test",
            target_under_test = ":" + name + "_policy_bridge",
        )
    _node(
        name = "allowed_policy_leaf",
        importpath = "github.com/sonic-net/sonic-gnmi/internal/hash",
        tags = ["manual"],
    )
    _allowed_test(
        name = "allowed_boundary_test",
        target_under_test = ":allowed_policy_leaf",
    )
