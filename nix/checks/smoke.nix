# Boots arclamp in dry-run with deploy/'s config and a throwaway token, then
# compiles a shader, so the V8 sandbox runs too.
{
  runCommand,
  arclamp,
  deployDir,
  curl,
  openssl,
}:
runCommand "arclamp-smoke"
  {
    nativeBuildInputs = [
      arclamp
      curl
      openssl
    ];
  }
  ''
    cd "$TMPDIR"
    openssl rand -hex 32 > token.key
    token=$(arclamp token mint -tokens service_tokens.json -token-key token.key smoke | grep '^arclamp-')

    # Dry run: no radio. It prints every frame to stdout, so that goes to a file.
    arclamp -config ${deployDir}/lights.json -tokens service_tokens.json -token-key token.key \
      -prelude ${deployDir}/prelude.js -sandbox ${arclamp}/bin/sandbox -auth ${deployDir}/auth.json \
      -addr 127.0.0.1:8080 -dry-run > arclamp.out 2>&1 &
    trap 'echo "--- arclamp output"; grep "\"level\"" arclamp.out | tail -20; kill %1 2>/dev/null || true' EXIT

    api() { curl -sSf -H "Authorization: Bearer $token" "$@"; }
    for _ in $(seq 50); do api -o /dev/null http://127.0.0.1:8080/v1/lights 2>/dev/null && break; sleep 0.2; done

    echo "lights: $(api http://127.0.0.1:8080/v1/lights | head -c 120)"
    echo "shader: $(api -H 'content-type: application/json' \
      -d '{"type":"js","script":"// smoke"}' http://127.0.0.1:8080/v1/scene/shader | head -c 120)"
    touch "$out"
  ''
