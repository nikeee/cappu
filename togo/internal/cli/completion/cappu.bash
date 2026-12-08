# bash completion for cappu
# Load it with: source <(cappu completion bash)

_cappu_files() {
  # $@: compgen -X filters (e.g. '!*.java'), or one empty for any file
  local f x
  COMPREPLY=()
  while IFS= read -r f; do
    COMPREPLY+=("$f")
  done < <(for x in "$@"; do compgen -f -X "$x" -- "$cur"; done; [[ -n $1 ]] && compgen -d -- "$cur")
  compopt -o filenames 2>/dev/null
}

_cappu() {
  local cur=${COMP_WORDS[COMP_CWORD]} prev=${COMP_WORDS[COMP_CWORD-1]}
  local cmd= args=0 i w

  for ((i = 1; i < COMP_CWORD; i++)); do
    w=${COMP_WORDS[i]}
    case $w in
      -c|--config|-o|--output|-p|--port|--format|--repo|--artifact|--out|--release|--class|--method|--include-tag|--exclude-tag) ((i++)) ;;
      -*) ;;
      *) if [[ -z $cmd ]]; then cmd=$w; else ((args++)); fi ;;
    esac
  done

  case $prev in
    -c|--config) _cappu_files ''; return ;;
    -o|--output) COMPREPLY=($(compgen -W "classes jar fat-jar" -- "$cur")); return ;;
    --format) COMPREPLY=($(compgen -W "text sarif" -- "$cur")); return ;;
    --out) COMPREPLY=($(compgen -d -- "$cur")); compopt -o filenames 2>/dev/null; return ;;
    -p|--port|--repo|--artifact|--release|--class|--method|--include-tag|--exclude-tag) return ;;
  esac

  if [[ -z $cmd ]]; then
    if [[ $cur == -* ]]; then
      COMPREPLY=($(compgen -W "-c --config -h --help --version" -- "$cur"))
    else
      COMPREPLY=($(compgen -W "init config-schema install update outdated tree add remove audit licenses verify search show publish compile check decompile format run test lsp dap bsp mcp version self-upgrade rage cache clean completion" -- "$cur"))
    fi
    return
  fi

  local flags= first= files=
  case $cmd in
    init) flags="-y --yes --with-schema" ;;
    install) flags="-v --verbose --locked" ;;
    tree|licenses|search|show) flags="--json" ;;
    audit) flags="--no-cache --format" ;;
    publish) flags="--repo" ;;
    compile) flags="-o --output --artifact -q --quiet"; files='!*.java' ;;
    check) files='!*.java' ;;
    format) flags="-w --write"; files='!*.java' ;;
    decompile) flags="--disasm --out --release"; files=('!*.class' '!*.jar') ;;
    run) flags="--jvm-arg=" ;;
    test) flags="--class --method --include-tag --exclude-tag --fail-fast --jvm-arg=" ;;
    lsp|dap) flags="-p --port" ;;
    bsp) flags="--install" ;;
    rage) flags="--open" ;;
    add) first="api implementation compileOnly runtimeOnly annotationProcessor testImplementation testRuntimeOnly testAnnotationProcessor platform"; flags="--classifier --exclude" ;;
    remove) first="api implementation compileOnly runtimeOnly annotationProcessor testImplementation testRuntimeOnly testAnnotationProcessor platform" ;;
    version) first="major minor patch" ;;
    cache) first="clean verify" ;;
    completion) first="bash zsh" ;;
  esac

  if [[ $cur == -* ]]; then
    COMPREPLY=($(compgen -W "$flags -c --config -h --help" -- "$cur"))
    # --jvm-arg takes its value after `=` only, so no space follows it.
    [[ ${#COMPREPLY[@]} == 1 && ${COMPREPLY[0]} == *= ]] && compopt -o nospace 2>/dev/null
  elif [[ -n $first ]]; then
    ((args == 0)) && COMPREPLY=($(compgen -W "$first" -- "$cur"))
  elif [[ -n $files ]]; then
    _cappu_files "${files[@]}"
  fi
}

complete -F _cappu cappu
