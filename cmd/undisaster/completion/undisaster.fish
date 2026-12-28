# fish completion for undisaster

function __undisaster_drills
    set -l words (commandline -opc)
    set -l config
    for i in (seq 2 (count $words))
        switch $words[$i]
            case -c --config
                test $i -lt (count $words); and set config -c $words[(math $i + 1)]
            case '--config=*'
                set config -c (string replace -- --config= '' $words[$i])
        end
    end
    set config (string replace -r -- '^~/' $HOME/ $config)
    $words[1] completion drills $config 2>/dev/null
end

complete -c undisaster -f
complete -c undisaster -n __fish_use_subcommand -a init -d 'write a starter undisaster.yaml'
complete -c undisaster -n __fish_use_subcommand -a recipes -d 'list the built-in recipes, or show one'
complete -c undisaster -n __fish_use_subcommand -a validate -d 'check the config file for mistakes'
complete -c undisaster -n __fish_use_subcommand -a check -d 'and that every backup opens, without restoring'
complete -c undisaster -n __fish_use_subcommand -a notify-test -d 'send every notification a made-up failure'
complete -c undisaster -n __fish_use_subcommand -a run -d 'run all drills, or the ones named'
complete -c undisaster -n __fish_use_subcommand -a status -d 'when each backup was last proven to restore'
complete -c undisaster -n __fish_use_subcommand -a clean -d 'remove leftovers of interrupted drills'
complete -c undisaster -n __fish_use_subcommand -a selftest -d 'prove that undisaster notices broken backups'
complete -c undisaster -n __fish_use_subcommand -a completion -d 'print completion for a shell'
complete -c undisaster -n __fish_use_subcommand -a version -d 'print the version'
complete -c undisaster -n __fish_use_subcommand -a help -d 'show how to use it'

complete -c undisaster -n '__fish_seen_subcommand_from init validate check notify-test run status clean' -s c -l config -r -F -d 'config file'
complete -c undisaster -n '__fish_seen_subcommand_from run status' -l json -d 'print JSON'
complete -c undisaster -n '__fish_seen_subcommand_from run status' -l html -r -F -d 'also write a status page'
complete -c undisaster -n '__fish_seen_subcommand_from run status' -l metrics -r -F -d 'also write metrics for Prometheus'
complete -c undisaster -n '__fish_seen_subcommand_from run' -l verbose -d 'show every step and app output'
complete -c undisaster -n '__fish_seen_subcommand_from run' -l due -d 'run only drills that are due'
complete -c undisaster -n '__fish_seen_subcommand_from run' -l jobs -x -d 'drills at the same time'
complete -c undisaster -n '__fish_seen_subcommand_from run' -l for -x -d 'start no more drills after this long, such as 3h'
complete -c undisaster -n '__fish_seen_subcommand_from run' -l accept-shrink -d 'let the backup be much smaller, once'
complete -c undisaster -n '__fish_seen_subcommand_from init' -l repo -r -F -d 'restic repository to write a config for'
complete -c undisaster -n '__fish_seen_subcommand_from init' -l password-file -r -F -d 'file with its password'
complete -c undisaster -n '__fish_seen_subcommand_from init' -l password-command -x -d 'command that prints its password'
complete -c undisaster -n '__fish_seen_subcommand_from init' -l env-file -r -F -d 'file with cloud credentials'
complete -c undisaster -n '__fish_seen_subcommand_from init' -l dir -r -F -d 'plain backup folder to write a config for'

complete -c undisaster -n '__fish_seen_subcommand_from run check' -a '(__undisaster_drills)' -d drill
complete -c undisaster -n '__fish_seen_subcommand_from recipes' -a "(undisaster recipes 2>/dev/null | string replace -r ' .*' '')" -d recipe
complete -c undisaster -n '__fish_seen_subcommand_from completion' -a 'bash zsh fish'
