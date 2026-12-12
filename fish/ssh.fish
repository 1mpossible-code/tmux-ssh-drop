function ssh --description 'Opt-in ssh-drop for interactive SSH'
    if test (count $argv) -eq 1; and status is-interactive; and isatty stdin; and isatty stdout; and command -q ssh-drop
        if not string match -q -- '-*' $argv[1]; and contains -- $argv[1] $ssh_drop_hosts
            command ssh-drop $argv
            return $status
        end
    end
    command ssh $argv
end
