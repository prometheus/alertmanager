module StringUtils exposing (testLinkify)

import Expect
import Test exposing (..)
import Utils.String exposing (linkify, linkifyAnnotation)


testLinkify : Test
testLinkify =
    describe "linkify"
        [ test "should linkify a url in the middle" <|
            \() ->
                Expect.equal (linkify "word1 http://url word2")
                    [ Err "word1 ", Ok "http://url", Err " word2" ]
        , test "should linkify a url in the beginning" <|
            \() ->
                Expect.equal (linkify "http://url word1 word2")
                    [ Ok "http://url", Err " word1 word2" ]
        , test "should linkify a url in the end" <|
            \() ->
                Expect.equal (linkify "word1 word2 http://url")
                    [ Err "word1 word2 ", Ok "http://url" ]
        , test "links root-relative paths in URL annotations" <|
            \() ->
                Expect.equal (linkifyAnnotation "runbook_url" "/docs/alert?q=1#fix")
                    [ Ok "/docs/alert?q=1#fix" ]
        , test "leaves ordinary paths as text" <|
            \() ->
                Expect.equal (linkifyAnnotation "description" "/var/log") [ Err "/var/log" ]
        , test "rejects authority references and paths containing whitespace" <|
            \() ->
                let
                    paths =
                        [ "//example.org"
                        , "/\\example.org"
                        , "/\t/example.org"
                        , "/some text"
                        , "/some\u{00A0}text"
                        , "/some\u{2003}text"
                        , "/some\u{2028}text"
                        , "/some\u{0085}text"
                        , "/some\u{0001}text"
                        ]
                in
                Expect.equal (List.map (linkifyAnnotation "runbook_url") paths)
                    (List.map (\path -> [ Err (String.join " " (String.words path)) ]) paths)
        ]
