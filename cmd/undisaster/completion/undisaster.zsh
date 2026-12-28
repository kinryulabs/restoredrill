#compdef undisaster

_undisaster_recipes() {
    local -a names
    names=(${${(f)"$(_call_program recipes $program recipes 2>/dev/null)"}%% *})
    (( $#names )) && compadd "$@" -a names
}

_undisaster_drills() {
    local -a names args
    local file=${opt_args[-c]:-${opt_args[--config]}}
    [[ -n $file ]] && args=(-c $file) # still quoted as typed, which _call_program undoes
    names=(${(f)"$(_call_program drills $program completion drills $args 2>/dev/null)"})
    (( $#names )) && compadd "$@" -a names
}

_undisaster() {
    local program=$words[1] state line
    local -A opt_args
    local -a commands config pages
    commands=(
        'init:write a starter undisaster.yaml'
        "recipes:list the built-in recipes, or show one's settings"
        'validate:check the config file for mistakes'
        'check:and that every backup opens, without restoring'
        'notify-test:send every notification a made-up failure'
        'run:run all drills, or the ones named'
        'status:when each backup was last proven to restore'
        'clean:remove leftovers of interrupted drills'
        'selftest:prove that undisaster notices broken backups'
        'completion:print completion for a shell'
        'version:print the version'
        'help:show how to use it'
    )
    config=('(-c --config)'{-c,--config}'[config file]:file:_files')
    pages=(
        '--json[print JSON]'
        '--html[also write a status page]:file:_files'
        '--metrics[also write metrics for Prometheus]:file:_files'
    )

    if (( CURRENT == 2 )); then
        _describe command commands
        return
    fi
    local cmd=$words[2]
    shift words
    (( CURRENT-- ))
    case $cmd in
        run)
            _arguments $config $pages \
                '--verbose[show every step and app output]' \
                '--due[run only drills that are due]' \
                '--jobs[drills at the same time]:number:' \
                '--for[start no more drills after this long, such as 3h]:time:' \
                '--accept-shrink[let the backup be much smaller than last time, once]' \
                '*:drill:_undisaster_drills'
            ;;
        check) _arguments $config '*:drill:_undisaster_drills' ;;
        status) _arguments $config $pages ;;
        init)
            _arguments $config \
                '--repo[restic repository to write a config for]:repository:_files' \
                '--password-file[file with its password]:file:_files' \
                '--password-command[command that prints its password]:command:' \
                '--env-file[file with cloud credentials]:file:_files' \
                '--dir[plain backup folder to write a config for]:folder:_files -/'
            ;;
        validate|notify-test|clean) _arguments $config ;;
        recipes) _arguments '1:recipe:_undisaster_recipes' ;;
        completion) _arguments '1:shell:(bash zsh fish)' ;;
    esac
}

if [[ $funcstack[1] == _undisaster ]]; then
    _undisaster "$@"
else
    compdef _undisaster undisaster
fi
