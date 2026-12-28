# bash completion for undisaster

_undisaster() {
    local cur=${COMP_WORDS[COMP_CWORD]} prev=${COMP_WORDS[COMP_CWORD-1]}
    local cmd="" config="" i word words=""
    COMPREPLY=()

    # Bash splits --config=FILE into three words.
    if [[ $cur == = ]]; then
        cur=
    elif [[ $prev == = && $COMP_CWORD -ge 2 ]]; then
        prev=${COMP_WORDS[COMP_CWORD-2]}
    fi

    for ((i = 1; i < COMP_CWORD; i++)); do
        word=${COMP_WORDS[i]}
        case $word in
            -c | --config)
                [[ ${COMP_WORDS[i+1]} == = ]] && ((i++))
                ((++i < COMP_CWORD)) && config=${COMP_WORDS[i]}
                ;;
            --html | --metrics | --jobs | --for | --repo | --password-file | --password-command | --env-file | --dir)
                [[ ${COMP_WORDS[i+1]} == = ]] && ((i++))
                ((i++))
                ;;
            -*) ;;
            *) [[ $cmd ]] || cmd=$word ;;
        esac
    done
    config=${config/#\~\//$HOME/}

    case $prev in
        -c | --config | --html | --metrics | --repo | --password-file | --env-file | --dir)
            compopt -o filenames
            local IFS=$'\n'
            COMPREPLY=($(compgen -f -- "$cur"))
            return
            ;;
        --jobs | --for | --password-command) return ;;
    esac

    if [[ -z $cmd ]]; then
        words="init recipes validate check notify-test run status clean selftest completion version help"
    elif [[ $cur == -* ]]; then
        case $cmd in
            run) words="--config --due --jobs --for --accept-shrink --json --verbose --html --metrics" ;;
            status) words="--config --json --html --metrics" ;;
            init) words="--config --repo --password-file --password-command --env-file --dir" ;;
            validate | check | notify-test | clean) words="--config" ;;
        esac
    else
        case $cmd in
            run | check) words=$("${COMP_WORDS[0]/#\~\//$HOME/}" completion drills ${config:+-c "$config"} 2>/dev/null) ;;
            recipes) words=$("${COMP_WORDS[0]/#\~\//$HOME/}" recipes 2>/dev/null | cut -d ' ' -f 1) ;;
            completion) words="bash zsh fish" ;;
        esac
    fi
    COMPREPLY=($(compgen -W "$words" -- "$cur"))
}
complete -F _undisaster undisaster
