package cli

import (
	"io"
	"strings"
)

func completionFuncName(name string) string {
	return strings.NewReplacer("-", "_", ":", "_", ".", "_").Replace(name)
}

func renderCompletionScript(w io.Writer, tmpl, prog, req string) error {
	rendered := strings.NewReplacer(
		"{{PROG}}", prog,
		"{{FUNC}}", completionFuncName(prog),
		"{{REQ}}", req,
		"{{BT}}", "`",
	).Replace(tmpl)
	_, err := io.WriteString(w, rendered)
	return err
}

// GenBashCompletion writes a dynamic Bash completion script delegating to __completeNoDesc.
func (c *Command) GenBashCompletion(w io.Writer) error {
	return renderCompletionScript(w, bashCompletionTemplate, c.Name(), ShellCompNoDescRequestCmd)
}

// GenZshCompletion writes a dynamic Zsh completion script delegating to __complete.
func (c *Command) GenZshCompletion(w io.Writer) error {
	return renderCompletionScript(w, zshCompletionTemplate, c.Name(), ShellCompRequestCmd)
}

// GenFishCompletion writes a dynamic Fish completion script delegating to __complete or __completeNoDesc.
func (c *Command) GenFishCompletion(w io.Writer, includeDesc bool) error {
	req := ShellCompRequestCmd
	if !includeDesc {
		req = ShellCompNoDescRequestCmd
	}
	return renderCompletionScript(w, fishCompletionTemplate, c.Name(), req)
}

// GenPowerShellCompletionWithDesc writes a dynamic PowerShell completion script delegating to __complete.
func (c *Command) GenPowerShellCompletionWithDesc(w io.Writer) error {
	return renderCompletionScript(w, powershellCompletionTemplate, c.Name(), ShellCompRequestCmd)
}

const bashCompletionTemplate = `# bash completion for {{PROG}} -*- shell-script -*-

__{{FUNC}}_trim_colon() {
    local cur="$1"
    if [[ "$cur" == *:* && "$COMP_WORDBREAKS" == *:* ]]; then
        local colon_prefix="${cur%"${cur##*:}"}"
        local i=${#COMPREPLY[*]}
        while [[ $((--i)) -ge 0 ]]; do
            COMPREPLY[$i]=${COMPREPLY[$i]#"$colon_prefix"}
        done
    fi
}

__{{FUNC}}_reassemble_words() {
    # Rejoin COMP_WORDS tokens split on '=' or ':' when bash-completion is absent.
    words=()
    cword=0
    local i=0 j=0 tok next
    while ((i < ${#COMP_WORDS[@]})); do
        tok="${COMP_WORDS[i]}"
        while ((i + 1 < ${#COMP_WORDS[@]})); do
            next="${COMP_WORDS[i+1]}"
            if [[ "$tok" == *= || "$tok" == *: || "$next" == "=" || "$next" == ":" || "$next" == =* || "$next" == :* ]]; then
                tok+="$next"
                ((i++))
                if ((i == COMP_CWORD)); then
                    cword=$j
                fi
                if [[ "$next" == "=" || "$next" == ":" ]]; then
                    if ((i + 1 < ${#COMP_WORDS[@]})); then
                        # Only attach the value following bare '=' or ':' if it isn't empty/separator.
                        if [[ -n "${COMP_WORDS[i+1]}" ]]; then
                            ((i++))
                            tok+="${COMP_WORDS[i]}"
                            if ((i == COMP_CWORD)); then
                                cword=$j
                            fi
                        fi
                    fi
                fi
            else
                break
            fi
        done
        if ((i == COMP_CWORD)); then
            cword=$j
        fi
        words+=("$tok")
        ((j++))
        ((i++))
    done
    cur="${words[cword]}"
    if ((cword > 0)); then
        prev="${words[cword-1]}"
    else
        prev=""
    fi
}

__{{FUNC}}_escape_candidate() {
    local val="$1"
    case "$val" in
        *[[:space:]]*|*'$'*|*';'*|*'|'*|*'&'*|*'('*|*')'*|*'<'*|*'>'*|*'?'*|*'*'*|*'['*|*']'*|*'{'*|*'}'*|*'"'*|*"'"*|*'\\'*|*'{{BT}}'*)
            printf '%q' "$val"
            ;;
        *)
            printf '%s' "$val"
            ;;
    esac
}

__{{FUNC}}_complete() {
    local cur prev words cword
    COMPREPLY=()
    if declare -F _init_completion >/dev/null 2>&1; then
        _init_completion -n "=:" || return
    else
        __{{FUNC}}_reassemble_words
    fi

    local -a req_args=()
    local i arg
    for ((i = 1; i < cword; i++)); do
        arg="${words[i]}"
        if [[ "$arg" == \"*\" && "$arg" == *\" ]]; then
            arg="${arg:1:${#arg}-2}"
        elif [[ "$arg" == \'*\' && "$arg" == *\' ]]; then
            arg="${arg:1:${#arg}-2}"
        fi
        if [[ "$arg" == "~" || "$arg" == "~/"* ]]; then
            arg="${HOME}${arg#\~}"
        fi
        req_args+=("$arg")
    done
    req_args+=("$cur")

    local prog="${words[0]}"
    if [[ "$prog" == "~" || "$prog" == "~/"* ]]; then
        prog="${HOME}${prog#\~}"
    fi

    local out directive line
    out=$("$prog" {{REQ}} "${req_args[@]}" 2>/dev/null)
    if [[ -z "$out" ]]; then
        return
    fi

    local -a lines=()
    while IFS= read -r line; do
        lines+=("$line")
    done <<< "$out"

    local last_idx=$((${#lines[@]} - 1))
    directive=0
    if ((last_idx >= 0)) && [[ "${lines[$last_idx]}" == :* ]]; then
        directive="${lines[$last_idx]#:}"
        unset 'lines[$last_idx]'
    fi

    if (((directive & 1) != 0)); then
        return
    fi

    if (((directive & 2) != 0)); then
        type compopt >/dev/null 2>&1 && compopt -o nospace
    fi

    if (((directive & 32) != 0)); then
        type compopt >/dev/null 2>&1 && compopt -o nosort 2>/dev/null
    fi

    local flag_prefix="" cur_val="$cur" out_prefix=""
    if [[ "$cur" == -*=* ]]; then
        flag_prefix="${cur%%=*}="
        cur_val="${cur#*=}"
        # Readline replaces only the text after '=' when '=' is in COMP_WORDBREAKS.
        if [[ "$COMP_WORDBREAKS" != *=* ]]; then
            out_prefix="$flag_prefix"
        fi
    fi

    if (((directive & 16) != 0)); then
        type compopt >/dev/null 2>&1 && compopt -o filenames
        while IFS= read -r line; do
            [[ -z "$line" ]] && continue
            COMPREPLY+=("${out_prefix}${line}")
        done < <(compgen -d -- "$cur_val")
        __{{FUNC}}_trim_colon "${out_prefix}${cur_val}"
        return
    fi

    if (((directive & 8) != 0)); then
        local ext expanded
        local -a matches=()
        while IFS= read -r line; do
            [[ -z "$line" ]] && continue
            matches+=("$line")
        done < <(compgen -f -- "$cur_val")
        for line in "${matches[@]}"; do
            expanded="${line/#\~/$HOME}"
            if [[ -d "$expanded" ]]; then
                COMPREPLY+=("${out_prefix}${line}")
            else
                for ext in "${lines[@]}"; do
                    [[ -z "$ext" ]] && continue
                    if [[ "$line" == *."$ext" ]]; then
                        COMPREPLY+=("${out_prefix}${line}")
                        break
                    fi
                done
            fi
        done
        type compopt >/dev/null 2>&1 && compopt -o filenames
        __{{FUNC}}_trim_colon "${out_prefix}${cur_val}"
        return
    fi

    for line in "${lines[@]}"; do
        [[ -z "$line" ]] && continue
        if [[ -n "$cur_val" && "$line" != "$cur_val"* ]]; then
            continue
        fi
        local escaped
        escaped=$(__{{FUNC}}_escape_candidate "$line")
        COMPREPLY+=("${out_prefix}${escaped}")
    done

    if ((${#COMPREPLY[@]} == 0)) && (((directive & 4) == 0)); then
        if type compopt >/dev/null 2>&1; then
            compopt -o default
        else
            while IFS= read -r line; do
                [[ -z "$line" ]] && continue
                COMPREPLY+=("${out_prefix}${line}")
            done < <(compgen -f -- "$cur_val")
        fi
        return
    fi

    __{{FUNC}}_trim_colon "${out_prefix}${cur_val}"
}

complete -F __{{FUNC}}_complete {{PROG}}
`

const zshCompletionTemplate = `#compdef {{PROG}}
compdef _{{PROG}} {{PROG}}

_{{PROG}}() {
    local shellCompDirectiveError=1
    local shellCompDirectiveNoSpace=2
    local shellCompDirectiveNoFileComp=4
    local shellCompDirectiveFilterFileExt=8
    local shellCompDirectiveFilterDirs=16
    local shellCompDirectiveKeepOrder=32

    local lastParam flagPrefix cmd out comp lastComp directive
    local -a completions req_args lines

    lastParam=${words[CURRENT]}
    if [[ "$lastParam" == -*=* ]]; then
        flagPrefix="${lastParam%%=*}="
    fi

    local -a raw_args
    raw_args=("${(@Q)words[2,CURRENT]}")
    req_args=()
    local arg
    for arg in "${raw_args[@]}"; do
        if [[ "$arg" == "~" || "$arg" == "~/"* ]]; then
            arg="${HOME}${arg#\~}"
        fi
        req_args+=("$arg")
    done
    if (( CURRENT > ${#words} )); then
        req_args+=("")
    fi

    cmd="${words[1]}"
    if [[ "$cmd" == \~* ]]; then
        cmd=${~cmd}
    fi

    out=$("$cmd" {{REQ}} "${req_args[@]}" 2>/dev/null)
    if [[ -z "$out" ]]; then
        return
    fi

    lines=("${(@f)out}")
    lastComp=${lines[-1]}
    directive=0
    if [[ "$lastComp" == :* ]]; then
        directive=${lastComp#:}
        if (( ${#lines[@]} > 1 )); then
            lines=("${(@)lines[1,-2]}")
        else
            lines=()
        fi
    fi

    if (((directive & shellCompDirectiveError) != 0)); then
        return
    fi

    if [[ -n "$flagPrefix" ]]; then
        compset -P 1 '*='
    fi

    if (((directive & shellCompDirectiveFilterDirs) != 0)); then
        _path_files -/
        return
    fi

    if (((directive & shellCompDirectiveFilterFileExt) != 0)); then
        local -a exts
        exts=()
        local ext
        for ext in "${lines[@]}"; do
            [[ -z "$ext" ]] && continue
            exts+=("$ext")
        done
        if (( ${#exts[@]} == 1 )); then
            _files -g "*.${exts[1]}"
            return
        elif (( ${#exts[@]} > 1 )); then
            _files -g "*.(${(j:|:)exts})"
            return
        fi
    fi

    local tab=$'\t'
    for comp in "${lines[@]}"; do
        [[ -z "$comp" ]] && continue
        if [[ "$comp" == *"$tab"* ]]; then
            local choice="${comp%%$tab*}"
            local desc="${comp#*$tab}"
            choice="${choice//:/\\:}"
            completions+=("${choice}:${desc}")
        else
            comp="${comp//:/\\:}"
            completions+=("${comp}")
        fi
    done

    if (( ${#completions[@]} > 0 )); then
        if (((directive & shellCompDirectiveKeepOrder) != 0)); then
            if (((directive & shellCompDirectiveNoSpace) != 0)); then
                _describe -V -t commands '{{PROG}}' completions -S ''
            else
                _describe -V -t commands '{{PROG}}' completions
            fi
        else
            if (((directive & shellCompDirectiveNoSpace) != 0)); then
                _describe -t commands '{{PROG}}' completions -S ''
            else
                _describe -t commands '{{PROG}}' completions
            fi
        fi
    elif (((directive & shellCompDirectiveNoFileComp) == 0)); then
        _files
    fi
}

if [ "$funcstack[1]" = "_{{PROG}}" ]; then
    _{{PROG}}
fi
`

const fishCompletionTemplate = `# fish completion for {{PROG}} -*- shell-script -*-

function __{{FUNC}}_perform_completion
    set -l args (commandline -opc)
    set -l rawLast (commandline -ct)
    set -l prog (string replace -r '^~(?=/|$)' "$HOME" -- $args[1])
    set -e args[1]

    set -l expandedArgs
    for arg in $args
        set -a expandedArgs (string replace -r '^~(?=/|$)' "$HOME" -- $arg)
    end

    set -l results ($prog {{REQ}} $expandedArgs $rawLast 2>/dev/null)
    for line in $results[-1..1]
        if test (string trim -- $line) = ""
            set results $results[1..-2]
        else
            break
        end
    end

    printf '%s\n' $results
end

function __{{FUNC}}_perform_completion_once
    if set -q __{{FUNC}}_perform_completion_once_result
        return 0
    end
    set --global __{{FUNC}}_perform_completion_once_result (__{{FUNC}}_perform_completion)
    return 0
end

function __{{FUNC}}_clear_perform_completion_once_result
    set --erase __{{FUNC}}_perform_completion_once_result
end

function __{{FUNC}}_requires_order_preservation
    __{{FUNC}}_perform_completion_once
    if test (count $__{{FUNC}}_perform_completion_once_result) -eq 0
        return 1
    end
    set -l last $__{{FUNC}}_perform_completion_once_result[-1]
    if not string match -q ':*' -- $last
        return 1
    end
    set -l directive (string sub -s 2 -- $last)
    test -n "$directive"; and test (math (math --scale 0 "$directive / 32") % 2) -ne 0
end

function __{{FUNC}}_prepare_completions
    __{{FUNC}}_perform_completion_once
    set -l results $__{{FUNC}}_perform_completion_once_result
    set --erase __{{FUNC}}_comp_results

    if test (count $results) -eq 0
        return 1
    end

    set -l directive 0
    if string match -q ':*' -- $results[-1]
        set directive (string sub -s 2 -- $results[-1])
        if test (count $results) -gt 1
            set results $results[1..-2]
        else
            set results
        end
    end

    # Error directive (1)
    if test (math (math --scale 0 "$directive / 1") % 2) -ne 0
        return 0
    end

    set -l rawLast (commandline -ct)
    set -l flagPrefix ""
    set -l valToComplete $rawLast
    if string match -q -- '-*=*' $rawLast
        set flagPrefix (string replace -r '=.*$' '=' -- $rawLast)
        set valToComplete (string replace -r '^[^=]*=' '' -- $rawLast)
    end

    # FilterDirs directive (16)
    if test (math (math --scale 0 "$directive / 16") % 2) -ne 0
        for dir in (__fish_complete_directories $valToComplete)
            set --append --global __{{FUNC}}_comp_results "$flagPrefix$dir"
        end
        return 0
    end

    # FilterFileExt directive (8)
    if test (math (math --scale 0 "$directive / 8") % 2) -ne 0
        for ext in $results
            if test -z "$ext"
                continue
            end
            for match in (__fish_complete_suffix --complete=$valToComplete ".$ext")
                set --append --global __{{FUNC}}_comp_results "$flagPrefix$match"
            end
        end
        return 0
    end

    set --global __{{FUNC}}_comp_results
    for line in $results
        if test -n "$line"
            set --append --global __{{FUNC}}_comp_results "$flagPrefix$line"
        end
    end

    set -l nospace (math (math --scale 0 "$directive / 2") % 2)
    set -l nofiles (math (math --scale 0 "$directive / 4") % 2)
    set -l numComps (count $__{{FUNC}}_comp_results)

    if test $numComps -eq 1; and test $nospace -ne 0
        set -l split (string split --max 1 \t $__{{FUNC}}_comp_results[1])
        set -l lastChar (string sub -s -1 -- $split[1])
        if not string match -r -q '[@=/:.,]' -- "$lastChar"
            set --global __{{FUNC}}_comp_results $split[1] $split[1].
        end
    end

    if test $numComps -eq 0; and test $nofiles -eq 0
        return 1
    end

    return 0
end

complete -c {{PROG}} -e
complete -c {{PROG}} -n '__{{FUNC}}_clear_perform_completion_once_result'
complete -c {{PROG}} -n 'not __{{FUNC}}_requires_order_preservation && __{{FUNC}}_prepare_completions' -f -a '$__{{FUNC}}_comp_results'
complete -k -c {{PROG}} -n '__{{FUNC}}_requires_order_preservation && __{{FUNC}}_prepare_completions' -f -a '$__{{FUNC}}_comp_results'
`

const powershellCompletionTemplate = `# powershell completion for {{PROG}}

Register-ArgumentCompleter -Native -CommandName '{{PROG}}' -ScriptBlock {
    param(
        $WordToComplete,
        $CommandAst,
        $CursorPosition
    )

    $ShellCompDirectiveError = 1
    $ShellCompDirectiveNoSpace = 2
    $ShellCompDirectiveNoFileComp = 4
    $ShellCompDirectiveFilterFileExt = 8
    $ShellCompDirectiveFilterDirs = 16

    $CommandElements = $CommandAst.CommandElements
    $Command = $CommandElements[0].Extent.Text
    if ($CommandElements[0] -is [System.Management.Automation.Language.StringConstantExpressionAst]) {
        $Command = $CommandElements[0].Value
    }

    $Args = @('{{REQ}}')
    for ($i = 1; $i -lt $CommandElements.Count; $i++) {
        $elem = $CommandElements[$i]
        if ($elem.Extent.StartOffset -ge $CursorPosition) {
            break
        }
        if ($elem.Extent.EndOffset -ge $CursorPosition -and $WordToComplete -ne '') {
            break
        }
        if ($elem -is [System.Management.Automation.Language.StringConstantExpressionAst]) {
            $Args += $elem.Value
        } else {
            $Args += $elem.Extent.Text
        }
    }

    # Older PowerShell and Legacy native argument passing drop bare empty strings.
    $Trailing = $WordToComplete
    if ($Trailing -eq '') {
        if ($PSVersionTable.PSVersion.Major -lt 7 -or ($PSVersionTable.PSVersion.Major -eq 7 -and $PSVersionTable.PSVersion.Minor -lt 3) -or $PSNativeCommandArgumentPassing -eq 'Legacy') {
            $Trailing = '""'
        }
    }
    $Args += $Trailing

    $Out = & $Command @Args 2>$null
    if (-not $Out) {
        return
    }

    $Lines = @($Out)
    $Directive = 0
    if ($Lines.Count -gt 0 -and $Lines[-1] -like ':*') {
        $Directive = [int]($Lines[-1].Substring(1))
        if ($Lines.Count -gt 1) {
            $Lines = $Lines[0..($Lines.Count - 2)]
        } else {
            $Lines = @()
        }
    }

    if (($Directive -band $ShellCompDirectiveError) -ne 0) {
        return
    }

    $FlagPrefix = ''
    $ValToComplete = $WordToComplete
    if ($WordToComplete -match '^(-+[^=]+=)(.*)$') {
        $FlagPrefix = $Matches[1]
        $ValToComplete = $Matches[2]
    }

    $Quote = {
        param([string]$Text)
        if ($Text -match '[\s''"{{BT}}$&|;<>@#()]') {
            return "'" + ($Text -replace "'", "''") + "'"
        }
        return $Text
    }

    $DirPrefix = ''
    if ($ValToComplete -match '^(.*[/\\])') {
        $DirPrefix = $Matches[1]
    }

    if (($Directive -band $ShellCompDirectiveFilterDirs) -ne 0) {
        $Items = Get-ChildItem -Directory -Path "$ValToComplete*" -ErrorAction SilentlyContinue
        foreach ($Item in $Items) {
            $Rel = "$DirPrefix$($Item.Name)"
            $Val = "$FlagPrefix$Rel"
            [System.Management.Automation.CompletionResult]::new((& $Quote $Val), $Item.Name, 'ProviderContainer', $Item.FullName)
        }
        return
    }

    if (($Directive -band $ShellCompDirectiveFilterFileExt) -ne 0) {
        $Exts = @($Lines | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
        $Items = Get-ChildItem -Path "$ValToComplete*" -ErrorAction SilentlyContinue
        foreach ($Item in $Items) {
            if ($Item.PSIsContainer -or ($Exts | Where-Object { $Item.Name -like "*.$_" })) {
                $Rel = "$DirPrefix$($Item.Name)"
                $Val = "$FlagPrefix$Rel"
                $Type = if ($Item.PSIsContainer) { 'ProviderContainer' } else { 'ProviderItem' }
                [System.Management.Automation.CompletionResult]::new((& $Quote $Val), $Item.Name, $Type, $Item.FullName)
            }
        }
        return
    }

    $Matched = @(foreach ($Line in $Lines) {
        if ([string]::IsNullOrWhiteSpace($Line)) { continue }
        $Parts = $Line -split '\t', 2
        $Raw = $Parts[0]
        if ($ValToComplete -ne '' -and -not $Raw.StartsWith($ValToComplete)) { continue }
        [PSCustomObject]@{
            Raw  = $Raw
            Desc = if ($Parts.Count -gt 1 -and $Parts[1] -ne '') { $Parts[1] } else { $Raw }
        }
    })

    $TrailingSpace = ''
    if ($Matched.Count -eq 1 -and ($Directive -band $ShellCompDirectiveNoSpace) -eq 0) {
        $TrailingSpace = ' '
    }

    if ($Matched.Count -gt 0) {
        foreach ($Entry in $Matched) {
            $Full = "$FlagPrefix$($Entry.Raw)"
            $Insert = (& $Quote $Full) + $TrailingSpace
            [System.Management.Automation.CompletionResult]::new($Insert, $Entry.Raw, 'ParameterValue', $Entry.Desc)
        }
        return
    }

    if (($Directive -band $ShellCompDirectiveNoFileComp) -ne 0) {
        # Emit an empty string to suppress PowerShell's default file completion fallback.
        return ""
    }
}
`
